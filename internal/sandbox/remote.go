package sandbox

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"sync"
	"time"
)

// Metadata keys the manager puts on its sandboxes in the sandbox service.
const (
	remoteInstanceKey = "sandbox-manager/instance"
	remoteNonceKey    = "sandbox-manager/nonce"
)

// RemoteConfig configures a RemoteService.
type RemoteConfig struct {
	// URL is the sandbox service's lifecycle API, http://host:port.
	URL string
	// APIKey is the manager's client key there.
	ServiceTicket string
	// Runtime is the sandbox service's runtime for the manager's pods: the
	// stock daemon, started when the sandbox binds the pod (start: on_bind),
	// with the pod token and one task slot (MaxTasksEnv) from the create's env.
	Runtime string
	// Instance names this manager's sandboxes in their metadata, so two
	// managers sharing a client key never take each other's.
	Instance string
	// TicketKey derives each pod token from a nonce kept in the sandbox's
	// metadata, so a restarted manager knows its pods' tokens again.
	TicketKey []byte
	MaxPods   int
	WarmPods  int
	// StartTimeout bounds create to the daemon's first call.
	StartTimeout time.Duration
	Notify       Notifier
	Audit        AuditWriter
	Log          *slog.Logger
	Now          func() time.Time
	HTTP         *http.Client
	// PollInterval is how often the sandboxes are listed. Zero means one second.
	PollInterval time.Duration
}

// RemoteService is the sandbox service as a client of the sandbox-service
// API: a pod here is a sandbox there. It keeps the semantics of KubeService:
// Create hands out a ready sandbox (its daemon has called the manager), and
// Delete deletes it.
type RemoteService struct {
	cfg RemoteConfig
	log *slog.Logger

	mu        sync.Mutex
	pods      map[PodID]*remotePod
	tickets   map[string]PodID
	seq       uint64
	wantUntil time.Time
	problem   string
	// listProblem is the problem a failed listing set, which the next
	// listing that succeeds clears.
	listProblem   string
	prunedTotal   int
	failures      []Failure
	failureCounts map[FailureKind]int
	creating      int
}

type remotePod struct {
	id        PodID
	ticket    string
	seq       uint64
	state     PodState
	createdAt time.Time
	readyAt   time.Time
	lastSeen  time.Time
	lostAt    time.Time
	reason    string
}

// NewRemote returns a remote sandbox service with no pods. Run starts it.
func NewRemote(cfg RemoteConfig) (*RemoteService, error) {
	switch {
	case cfg.URL == "" || cfg.ServiceTicket == "" || cfg.Runtime == "":
		return nil, errors.New("the sandbox service needs its URL, the manager's API key and a runtime")
	case len(cfg.TicketKey) < 16:
		return nil, errors.New("the sandbox service needs a key to derive pod tokens")
	case cfg.WarmPods < 0 || cfg.MaxPods < 0 || (cfg.MaxPods > 0 && cfg.WarmPods > cfg.MaxPods):
		return nil, errors.New("warm pods must be between 0 and the most pods")
	}
	if cfg.MaxPods == 0 {
		cfg.MaxPods = DefaultMaxPods
	}
	if cfg.StartTimeout == 0 {
		cfg.StartTimeout = DefaultStartTimeout
	}
	if cfg.Instance == "" {
		cfg.Instance = "sandbox-manager"
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.HTTP == nil {
		cfg.HTTP = &http.Client{Timeout: 30 * time.Second}
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = time.Second
	}
	return &RemoteService{cfg: cfg, log: cfg.Log, pods: map[PodID]*remotePod{}, tickets: map[string]PodID{},
		failureCounts: map[FailureKind]int{}}, nil
}

func (r *RemoteService) MaxPods() int                { return r.cfg.MaxPods }
func (r *RemoteService) StartTimeout() time.Duration { return r.cfg.StartTimeout }

func (r *RemoteService) ticketFor(nonce string) string {
	m := hmac.New(sha256.New, r.cfg.TicketKey)
	m.Write([]byte("pod-token\x00" + nonce))
	return podTicketPrefix + hex.EncodeToString(m.Sum(nil))
}

// ---- the API ---------------------------------------------------------------

type remoteSandbox struct {
	ID     string `json:"id"`
	Status struct {
		State   string `json:"state"`
		Reason  string `json:"reason"`
		Message string `json:"message"`
	} `json:"status"`
	Metadata  map[string]string `json:"metadata"`
	CreatedAt time.Time         `json:"createdAt"`
}

func (r *RemoteService) call(ctx context.Context, method, path string, body any, hdr map[string]string, out any) (int, error) {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, r.cfg.URL+"/v1"+path, rd)
	if err != nil {
		return 0, err
	}
	req.Header.Set("OPEN-SANDBOX-API-KEY", r.cfg.ServiceTicket)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := r.cfg.HTTP.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode/100 != 2 {
		var e struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(raw, &e)
		return resp.StatusCode, fmt.Errorf("sandbox service: %s %s: HTTP %d: %s", method, path, resp.StatusCode, e.Message)
	}
	if out != nil && len(raw) > 0 {
		return resp.StatusCode, json.Unmarshal(raw, out)
	}
	return resp.StatusCode, nil
}

// list returns this manager's sandboxes that have not ended.
func (r *RemoteService) list(ctx context.Context) (map[string]remoteSandbox, error) {
	filter := url.QueryEscape(url.Values{remoteInstanceKey: {r.cfg.Instance}}.Encode())
	out := map[string]remoteSandbox{}
	for page := 1; ; page++ {
		var resp struct {
			Items      []remoteSandbox `json:"items"`
			Pagination struct {
				HasNextPage bool `json:"hasNextPage"`
			} `json:"pagination"`
		}
		if _, err := r.call(ctx, http.MethodGet, "/sandboxes?pageSize=200&page="+strconv.Itoa(page)+"&metadata="+filter, nil, nil, &resp); err != nil {
			return nil, err
		}
		for _, sb := range resp.Items {
			out[sb.ID] = sb
		}
		if !resp.Pagination.HasNextPage {
			return out, nil
		}
	}
}

func (r *RemoteService) create(ctx context.Context) {
	nonce := randomHex(16)
	ticket := r.ticketFor(nonce)
	body := map[string]any{
		"extensions": map[string]any{"runtime": r.cfg.Runtime},
		"env":        map[string]string{PodTicketEnv: ticket, MaxTasksEnv: "1"},
		"metadata":   map[string]string{remoteInstanceKey: r.cfg.Instance, remoteNonceKey: nonce},
	}
	var sb remoteSandbox
	_, err := r.call(ctx, http.MethodPost, "/sandboxes", body, map[string]string{"Idempotency-Key": nonce}, &sb)
	defer r.lock()()
	r.creating--
	if err != nil {
		r.failLocked(Failure{At: r.cfg.Now(), Phase: PhaseCreate, Kind: FailAPI, What: err.Error(), Advice: adviceAPI})
		r.problem = err.Error()
		return
	}
	r.seq++
	id := PodID(sb.ID)
	r.pods[id] = &remotePod{id: id, ticket: ticket, seq: r.seq, state: PodStarting, createdAt: r.cfg.Now()}
	r.tickets[ticket] = id
	r.log.Info("pod requested", "pod", id)
}

func (r *RemoteService) lock() (unlock func()) {
	r.mu.Lock()
	return func() { r.mu.Unlock() }
}

func (r *RemoteService) failLocked(f Failure) {
	r.failures = append(r.failures, f)
	if len(r.failures) > keptFailures {
		r.failures = r.failures[len(r.failures)-keptFailures:]
	}
	r.failureCounts[f.Kind]++
}

// Run follows the sandboxes, times out those whose daemon does not call, and
// keeps the warm ones, until ctx ends.
func (r *RemoteService) Run(ctx context.Context) {
	t := time.NewTicker(r.cfg.PollInterval)
	defer t.Stop()
	for {
		r.tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (r *RemoteService) tick(ctx context.Context) {
	remote, err := r.list(ctx)
	if err != nil {
		r.log.Warn("list sandboxes", "error", err.Error())
		defer r.lock()()
		r.problem, r.listProblem = err.Error(), err.Error()
		return
	}
	now := r.cfg.Now()
	var lost []func()
	var drop []PodID
	unlock := r.lock()
	if r.problem == r.listProblem {
		r.problem = ""
	}
	r.listProblem = ""
	for _, pd := range r.pods {
		if pd.state == PodLost {
			if now.Sub(pd.lostAt) > DefaultLostRetention {
				delete(r.pods, pd.id)
				r.prunedTotal++
			}
			continue
		}
		sb, ok := remote[string(pd.id)]
		gone := !ok || sb.Status.State == "Failed" || sb.Status.State == "Stopping"
		if gone && now.Sub(pd.createdAt) < 5*time.Second {
			continue // a create the list may not show yet
		}
		switch {
		case gone:
			why := "the sandbox ended"
			if ok && sb.Status.Message != "" {
				why = sb.Status.Message
			}
			f := Failure{At: now, Pod: pd.id, Phase: PhaseRun, Kind: FailDeleted, What: why, Advice: adviceRunAgain}
			if pd.state == PodStarting {
				f.Phase = PhaseStart
			}
			r.failLocked(f)
			held := pd.state == PodHeld
			r.loseLocked(pd, why, now)
			if held && r.cfg.Notify != nil {
				id := pd.id
				lost = append(lost, func() { r.cfg.Notify.Lost(id, why) })
			}
			drop = append(drop, pd.id)
		case pd.state == PodStarting && now.Sub(pd.createdAt) > r.cfg.StartTimeout:
			f := Failure{At: now, Pod: pd.id, Phase: PhaseStart, Kind: FailStartTimeout,
				What: fmt.Sprintf("pod %s did not start within %s (sandbox %s)", pd.id, r.cfg.StartTimeout, sb.Status.State), Advice: adviceStartCheck}
			r.failLocked(f)
			r.problem = f.String()
			r.loseLocked(pd, f.String(), now)
			drop = append(drop, pd.id)
		}
	}
	// Top up: the warm count, plus one while a Create found none.
	want := r.cfg.WarmPods
	if now.Before(r.wantUntil) {
		want++
	}
	ready, live := 0, 0
	for _, pd := range r.pods {
		if pd.state == PodStarting || pd.state == PodFree {
			ready++
		}
		if pd.state != PodLost {
			live++
		}
	}
	toCreate := 0
	for ready+r.creating+toCreate < want && live+r.creating+toCreate < r.cfg.MaxPods {
		toCreate++
	}
	r.creating += toCreate
	unlock()
	for _, f := range lost {
		f()
	}
	for _, id := range drop {
		r.deleteRemote(ctx, id)
	}
	for i := 0; i < toCreate; i++ {
		r.create(ctx)
	}
}

func (r *RemoteService) loseLocked(pd *remotePod, why string, now time.Time) {
	pd.state, pd.lostAt, pd.reason = PodLost, now, why
	delete(r.tickets, pd.ticket)
}

func (r *RemoteService) deleteRemote(ctx context.Context, id PodID) {
	code, err := r.call(ctx, http.MethodDelete, "/sandboxes/"+url.PathEscape(string(id)), nil, nil, nil)
	if err != nil && code != http.StatusNotFound {
		r.log.Warn("delete sandbox", "pod", id, "error", err.Error())
	}
}

// Authenticate returns the pod holding the pod token; the first call makes
// a starting pod ready.
func (r *RemoteService) Authenticate(ticket string) (PodID, bool) {
	defer r.lock()()
	id, ok := r.tickets[ticket]
	if !ok {
		return "", false
	}
	pd := r.pods[id]
	if pd == nil || pd.state == PodLost {
		return "", false
	}
	now := r.cfg.Now()
	pd.lastSeen = now
	if pd.state == PodStarting {
		pd.state, pd.readyAt = PodFree, now
		r.problem = ""
		r.log.Info("pod ready", "pod", pd.id, "after", now.Sub(pd.createdAt).Round(time.Millisecond).String())
	}
	return id, true
}

// Create acquires a ready pod no one holds; ErrNoCapacity with none.
func (r *RemoteService) Create(ctx context.Context) (PodID, error) {
	defer r.lock()()
	var pick *remotePod
	for _, pd := range r.pods {
		if pd.state == PodFree && (pick == nil || pd.readyAt.Before(pick.readyAt) || pd.readyAt.Equal(pick.readyAt) && pd.seq < pick.seq) {
			pick = pd
		}
	}
	if pick == nil {
		r.wantUntil = r.cfg.Now().Add(r.cfg.StartTimeout)
		if r.problem != "" {
			return "", fmt.Errorf("%w: %s", ErrNoCapacity, r.problem)
		}
		return "", ErrNoCapacity
	}
	pick.state = PodHeld
	return pick.id, nil
}

// Delete deletes a pod's sandbox. A lost or unknown pod is left alone.
func (r *RemoteService) Delete(ctx context.Context, id PodID, label AuditLabel) error {
	unlock := r.lock()
	pd := r.pods[id]
	if pd == nil || pd.state == PodLost {
		unlock()
		return nil
	}
	delete(r.pods, id)
	delete(r.tickets, pd.ticket)
	unlock()
	r.log.Info("pod deleted", "pod", id, "reason", label.Reason)
	if r.cfg.Audit != nil {
		r.cfg.Audit.Record(AuditRecord{Time: r.cfg.Now().UTC(), Action: AuditDelete, Decision: AuditAllow,
			Reason: "pod deleted: " + label.Reason, TaskID: label.TaskID, WorkspaceID: label.WorkspaceID,
			Initiator: label.Initiator, PodID: string(id), PodName: string(id)})
	}
	r.deleteRemote(ctx, id)
	return nil
}

// Adopt takes over the sandboxes a previous run held and deletes the rest of
// this manager's.
func (r *RemoteService) Adopt(ctx context.Context, held []PodID) error {
	remote, err := r.list(ctx)
	if err != nil {
		return err
	}
	keep := map[PodID]bool{}
	for _, id := range held {
		keep[id] = true
	}
	ids := make([]string, 0, len(remote))
	for id := range remote {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var drop []PodID
	unlock := r.lock()
	now := r.cfg.Now()
	for _, id := range ids {
		sb := remote[id]
		nonce := sb.Metadata[remoteNonceKey]
		if !keep[PodID(id)] || nonce == "" || sb.Status.State == "Failed" {
			drop = append(drop, PodID(id))
			continue
		}
		r.seq++
		ticket := r.ticketFor(nonce)
		r.pods[PodID(id)] = &remotePod{id: PodID(id), ticket: ticket, seq: r.seq, state: PodHeld, createdAt: sb.CreatedAt, readyAt: now}
		r.tickets[ticket] = PodID(id)
	}
	unlock()
	for _, id := range drop {
		r.deleteRemote(ctx, id)
	}
	r.log.Info("pods adopted", "held", len(ids)-len(drop), "deleted", len(drop))
	return nil
}

// Pod reports one pod.
func (r *RemoteService) Pod(id PodID) (PodInfo, bool) {
	defer r.lock()()
	pd := r.pods[id]
	if pd == nil {
		return PodInfo{}, false
	}
	return pd.info(), true
}

// Inventory lists the pods in creation order.
func (r *RemoteService) Inventory() Inventory {
	defer r.lock()()
	list := make([]*remotePod, 0, len(r.pods))
	for _, pd := range r.pods {
		list = append(list, pd)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].seq < list[j].seq })
	inv := Inventory{Pods: make([]PodInfo, 0, len(list)), PrunedTotal: r.prunedTotal, Problem: r.problem,
		FailureCounts: make(map[FailureKind]int, len(r.failureCounts))}
	for i := len(r.failures) - 1; i >= 0; i-- {
		inv.Failures = append(inv.Failures, r.failures[i])
	}
	for k, n := range r.failureCounts {
		inv.FailureCounts[k] = n
	}
	for _, pd := range list {
		inv.Pods = append(inv.Pods, pd.info())
	}
	return inv
}

func (pd *remotePod) info() PodInfo {
	return PodInfo{ID: pd.id, Label: string(pd.id), State: pd.state, CreatedAt: pd.createdAt, LastSeen: pd.lastSeen, Reason: pd.reason}
}

// PutFiles is not supported.
func (r *RemoteService) PutFiles(context.Context, PodID, string, io.Reader) error {
	return ErrUnsupported
}

// GetFiles is not supported.
func (r *RemoteService) GetFiles(context.Context, PodID, string) (io.ReadCloser, error) {
	return nil, ErrUnsupported
}

// Exec is not supported.
func (r *RemoteService) Exec(context.Context, PodID, Command) (Result, error) {
	return Result{}, ErrUnsupported
}

var _ Service = (*RemoteService)(nil)
