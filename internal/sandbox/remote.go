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
	// RemoteTaskKey names the task the sandbox runs, for the sandbox
	// gateway, which resolves a caller's address to its sandbox.
	RemoteTaskKey = "sandbox-manager/task"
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
// API: a pod here is a sandbox there, whose ID outlives its Kubernetes pods.
// Create hands out a ready sandbox (its daemon has called the manager),
// Delete deletes it, Pause and Resume keep its files across a time with no
// pod. Each held sandbox is wanted running or paused; every listing brings
// it there, asking the service again when nothing is on its way, so a call
// a restart cut off is made again and a pause or resume the service gave up
// on is reported lost.
type RemoteService struct {
	cfg RemoteConfig
	log *slog.Logger

	mu        sync.Mutex
	pods      map[PodID]*remotePod
	tickets   map[string]PodID
	seq       uint64
	wantUntil time.Time
	// wanted is how many ready pods the caller's work in sight wants
	// (Want), beyond which free pods are spares.
	wanted  int
	problem string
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
	// lifetime is how long the service gave the sandbox at its create; each
	// resume renews it for as long.
	lifetime time.Duration
	// gen is the sandbox's latest generation listed; serveGen is the first
	// that may serve once resumed (set by a pause to the one after it).
	gen, serveGen int
	// askedAt is when the service was first called for the pause or resume
	// under way (zero while a resume waits for the pause before it), and
	// calledAt when it was last called: a listing within askAgain of the
	// call may predate it, so it does not call again. A resume's start
	// timeout counts from askedAt.
	askedAt, calledAt time.Time
	// ranSince is the service's time of the transition the sandbox was last
	// listed running at outside a pause: a pause failure listed with it is
	// an earlier pause's.
	ranSince time.Time
	// after is the pausing pod whose room a resume waits for: the budget
	// had no room for it, and that pod's pause frees one.
	after PodID
}

// pauseGaveWay reports whether a listing shows the sandbox back running
// from a pause, failed or cancelled, since it last ran: a reason an earlier
// pause left, listed before this one landed, does not count.
func (pd *remotePod) pauseGaveWay(sb remoteSandbox) bool {
	if sb.Status.State != remoteRunning || (sb.Status.Reason != remotePauseFailed && sb.Status.Reason != remotePauseCancelled) {
		return false
	}
	at := sb.Status.LastTransitionAt
	return at.IsZero() || at.After(pd.ranSince)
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

// The sandbox service's states, and the reasons a sandbox carries back to
// Running when a pause gives way.
const (
	remoteRunning  = "Running"
	remotePausing  = "Pausing"
	remotePaused   = "Paused"
	remoteResuming = "Resuming"
	remoteFailed   = "Failed"
	remoteStopping = "Stopping"

	remotePauseFailed    = "PAUSE_FAILED"
	remotePauseCancelled = "PAUSE_CANCELLED"
)

type remoteSandbox struct {
	ID     string `json:"id"`
	Status struct {
		State   string `json:"state"`
		Reason  string `json:"reason"`
		Message string `json:"message"`
		// LastTransitionAt is when the state last changed, on the
		// service's clock.
		LastTransitionAt time.Time `json:"lastTransitionAt"`
	} `json:"status"`
	Metadata   map[string]string `json:"metadata"`
	Extensions map[string]string `json:"extensions"`
	CreatedAt  time.Time         `json:"createdAt"`
	ExpiresAt  time.Time         `json:"expiresAt"`
}

// generation is the number of the sandbox's incarnation, 0 when not said.
func (sb remoteSandbox) generation() int {
	n, _ := strconv.Atoi(sb.Extensions["generation"])
	return n
}

// lifetime is how long the service gave the sandbox at its create.
func (sb remoteSandbox) lifetime() time.Duration {
	if sb.ExpiresAt.IsZero() || sb.CreatedAt.IsZero() {
		return 0
	}
	return sb.ExpiresAt.Sub(sb.CreatedAt)
}

// why is the sandbox's status in words, for a pod reported lost: the
// service's message, which members may read, else fallback with its reason.
func (sb remoteSandbox) why(fallback string) string {
	switch {
	case sb.Status.Message != "":
		return sb.Status.Message
	case sb.Status.Reason != "":
		return fallback + " (" + sb.Status.Reason + ")"
	}
	return fallback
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
	r.pods[id] = &remotePod{id: id, ticket: ticket, seq: r.seq, state: PodStarting, createdAt: r.cfg.Now(),
		lifetime: sb.lifetime(), gen: sb.generation()}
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

// Run follows the sandboxes, times out those whose daemon does not call,
// brings each held one to the state it is wanted in, and keeps the warm
// ones, until ctx ends.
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

// step is what a listing leaves to do for one pod once the lock is let go.
type step int

const (
	stepNone step = iota
	// stepPause and stepResume ask the service again: the sandbox is not in
	// the state it is wanted in and nothing is on its way there.
	stepPause
	stepResume
	// stepLose reports a held pod lost and deletes its sandbox.
	stepLose
	// stepDrop deletes the sandbox of a pod no one held.
	stepDrop
)

func (r *RemoteService) tick(ctx context.Context) {
	remote, err := r.list(ctx)
	if err != nil {
		r.log.Warn("list sandboxes", "error", err.Error())
		defer r.lock()()
		r.problem, r.listProblem = err.Error(), err.Error()
		return
	}
	now := r.cfg.Now()
	type todo struct {
		id   PodID
		step step
		why  string
	}
	var todos []todo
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
		if !ok && pd.state == PodStarting && now.Sub(pd.createdAt) < 5*time.Second {
			continue // a create the list may not show yet
		}
		st, why := r.followLocked(pd, sb, ok, now)
		if st != stepNone {
			todos = append(todos, todo{pd.id, st, why})
		}
	}
	// Top up: the warm count, or as many as the work in sight wants (Want),
	// plus one while a Create found none. A create binds one of the
	// service's warm pods, so a burst gets its pods in one listing. Paused
	// pods run no pod, so they take no room.
	want := max(r.cfg.WarmPods, r.wanted)
	if now.Before(r.wantUntil) {
		want++
	}
	ready, live := 0, 0
	var free []*remotePod
	for _, pd := range r.pods {
		if pd.state == PodStarting || pd.state == PodFree {
			ready++
		}
		if pd.state == PodFree {
			free = append(free, pd)
		}
		if pd.state != PodLost && pd.state != PodPaused {
			live++
		}
	}
	// Let the spares a burst left go, newest first, once free a while.
	sort.Slice(free, func(i, j int) bool { return free[i].readyAt.After(free[j].readyAt) })
	for _, pd := range free {
		if ready <= want {
			break
		}
		if now.Sub(pd.readyAt) < spareGrace {
			continue
		}
		delete(r.pods, pd.id)
		delete(r.tickets, pd.ticket)
		ready--
		live--
		todos = append(todos, todo{pd.id, stepDrop, ""})
		r.log.Info("spare pod deleted", "pod", pd.id)
	}
	toCreate := 0
	for ready+r.creating+toCreate < want && live+r.creating+toCreate < r.cfg.MaxPods {
		toCreate++
	}
	r.creating += toCreate
	unlock()
	for _, t := range todos {
		switch t.step {
		case stepLose:
			if r.cfg.Notify != nil {
				r.cfg.Notify.Lost(t.id, t.why)
			}
			r.deleteRemote(ctx, t.id)
		case stepDrop:
			r.deleteRemote(ctx, t.id)
		case stepPause:
			if err := r.pauseRemote(ctx, t.id); err != nil {
				r.pauseRefused(ctx, t.id, err)
			}
		case stepResume:
			r.resumeRemote(ctx, t.id)
		}
	}
	for i := 0; i < toCreate; i++ {
		r.create(ctx)
	}
}

// followLocked brings a pod's state in line with its sandbox as listed (ok
// false: not listed) and says what is left to do. Callers hold r.mu.
func (r *RemoteService) followLocked(pd *remotePod, sb remoteSandbox, ok bool, now time.Time) (step, string) {
	state := sb.Status.State
	if ok {
		pd.gen = max(pd.gen, sb.generation())
		if pd.lifetime == 0 {
			pd.lifetime = sb.lifetime()
		}
		if state == remoteRunning && (pd.state == PodStarting || pd.state == PodFree || pd.state == PodHeld) {
			pd.ranSince = sb.Status.LastTransitionAt
		}
	}
	if !ok || state == remoteFailed || state == remoteStopping {
		why := "the sandbox ended"
		if ok {
			why = sb.why(why)
		}
		if pd.state == PodPaused {
			// Its hold ran out in the service (paused_ttl, expiry): nothing
			// ran there.
			r.loseLocked(pd, "the paused sandbox ended: "+why, now)
			r.log.Info("paused sandbox ended", "pod", pd.id, "why", why)
			return stepLose, "the paused sandbox ended: " + why
		}
		f := Failure{At: now, Pod: pd.id, Phase: PhaseRun, Kind: FailDeleted, What: why, Advice: adviceRunAgain}
		if pd.state == PodStarting || pd.state == PodResuming {
			f.Phase = PhaseStart
		}
		r.failLocked(f)
		held := pd.state.Holds()
		r.loseLocked(pd, why, now)
		if held {
			return stepLose, why
		}
		return stepDrop, ""
	}
	switch pd.state {
	case PodStarting:
		if now.Sub(pd.createdAt) > r.cfg.StartTimeout {
			f := Failure{At: now, Pod: pd.id, Phase: PhaseStart, Kind: FailStartTimeout,
				What: fmt.Sprintf("pod %s did not start within %s (sandbox %s)", pd.id, r.cfg.StartTimeout, state), Advice: adviceStartCheck}
			r.failLocked(f)
			r.problem = f.String()
			r.loseLocked(pd, f.String(), now)
			return stepDrop, ""
		}
	case PodHeld:
		if state == remotePausing || state == remotePaused {
			// The service paused it on its own (an idle policy on the
			// manager's runtime): its pod and whatever ran there are gone.
			why := sb.why("the sandbox service paused the sandbox")
			r.loseLocked(pd, why, now)
			return stepLose, why
		}
	case PodPausing:
		switch {
		case state == remotePaused:
			pd.state = PodPaused
			r.log.Info("pod paused", "pod", pd.id, "after", now.Sub(pd.askedAt).Round(time.Millisecond).String())
		case pd.pauseGaveWay(sb):
			why := "the sandbox could not be paused: " + sb.why("the pause failed")
			r.loseLocked(pd, why, now)
			return stepLose, why
		case state == remoteRunning && now.Sub(pd.calledAt) > askAgain:
			pd.calledAt = now
			return stepPause, ""
		}
	case PodPaused:
		if state == remoteRunning || state == remoteResuming {
			// Resumed by someone else: wanted paused, so paused again.
			pd.state, pd.askedAt = PodPausing, now
			if state == remoteRunning {
				pd.calledAt = now
				return stepPause, ""
			}
		}
	case PodResuming:
		switch {
		case state == remoteRunning && (pd.gen >= pd.serveGen || pd.pauseGaveWay(sb)):
			// A new incarnation runs, or the pause never happened and the
			// one before still does: either way, files intact.
			pd.state, pd.serveGen, pd.readyAt = PodHeld, pd.gen, now
			r.log.Info("pod resumed", "pod", pd.id, "generation", pd.gen)
		case !pd.askedAt.IsZero() && now.Sub(pd.askedAt) > r.cfg.StartTimeout:
			why := fmt.Sprintf("the sandbox did not resume within %s (sandbox %s)", r.cfg.StartTimeout, state)
			r.failLocked(Failure{At: now, Pod: pd.id, Phase: PhaseStart, Kind: FailStartTimeout, What: why, Advice: adviceStartCheck})
			r.loseLocked(pd, why, now)
			return stepLose, why
		case state == remotePaused && sb.Status.Reason != "":
			why := "the sandbox could not be resumed: " + sb.why("the resume failed")
			r.failLocked(Failure{At: now, Pod: pd.id, Phase: PhaseStart, Kind: FailResume, What: why, Advice: adviceRunAgain})
			r.loseLocked(pd, why, now)
			return stepLose, why
		case state == remotePaused && pd.after != "" && !r.afterPausedLocked(pd):
			// Waits for the pause whose room it takes.
		case state == remotePaused && now.Sub(pd.calledAt) > askAgain:
			pd.after = ""
			if pd.askedAt.IsZero() {
				pd.askedAt = now
			}
			pd.calledAt = now
			return stepResume, ""
		}
	}
	return stepNone, ""
}

func (r *RemoteService) loseLocked(pd *remotePod, why string, now time.Time) {
	pd.state, pd.lostAt, pd.reason, pd.after = PodLost, now, why, ""
	delete(r.tickets, pd.ticket)
}

func (r *RemoteService) deleteRemote(ctx context.Context, id PodID) {
	code, err := r.call(ctx, http.MethodDelete, "/sandboxes/"+url.PathEscape(string(id)), nil, nil, nil)
	if err != nil && code != http.StatusNotFound {
		r.log.Warn("delete sandbox", "pod", id, "error", err.Error())
	}
}

// pauseRemote asks the service to pause a sandbox. A refusal (the runtime
// keeps no snapshot, the sandbox is in no state to pause) is returned; a
// failed call is left to the next listing, which asks again.
func (r *RemoteService) pauseRemote(ctx context.Context, id PodID) error {
	code, err := r.call(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(string(id))+"/pause", nil, nil, nil)
	if err == nil {
		return nil
	}
	if code/100 == 4 {
		return err
	}
	r.log.Warn("pause sandbox; asked again at the next listing", "pod", id, "error", err.Error())
	return nil
}

// pauseRefused loses a pod whose pause, asked again, the service refused,
// as one whose pause it gave up on: its sandbox runs and cannot be paused.
func (r *RemoteService) pauseRefused(ctx context.Context, id PodID, err error) {
	why := "the sandbox could not be paused: " + err.Error()
	unlock := r.lock()
	pd := r.pods[id]
	if pd == nil || pd.state != PodPausing {
		unlock()
		return
	}
	r.loseLocked(pd, why, r.cfg.Now())
	unlock()
	if r.cfg.Notify != nil {
		r.cfg.Notify.Lost(id, why)
	}
	r.deleteRemote(ctx, id)
}

// resumeRemote asks the service to resume a sandbox and renews its expiry
// for the lifetime it was created with, so a key in use is never cut off
// mid-task. A failed call is left to the next listing: one the service
// refuses because the sandbox is still pausing included.
func (r *RemoteService) resumeRemote(ctx context.Context, id PodID) {
	if _, err := r.call(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(string(id))+"/resume", nil, nil, nil); err != nil {
		r.log.Info("resume sandbox; asked again at the next listing", "pod", id, "error", err.Error())
		return
	}
	unlock := r.lock()
	life := time.Duration(0)
	if pd := r.pods[id]; pd != nil {
		life = pd.lifetime
	}
	unlock()
	if life <= 0 {
		return
	}
	at := r.cfg.Now().Add(life).UTC().Format(time.RFC3339Nano)
	if _, err := r.call(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(string(id))+"/renew-expiration", map[string]string{"expiresAt": at}, nil, nil); err != nil {
		r.log.Warn("renew the sandbox's expiry", "pod", id, "error", err.Error())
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

// askAgain is how long after a call to pause or resume a sandbox the
// listings call again while the service shows nothing on its way.
const askAgain = 10 * time.Second

// spareGrace is how long a free pod beyond what is wanted is kept, so a
// claim in flight finds it.
const spareGrace = time.Minute

// Want says how many ready pods the work in sight could take now; the
// listings keep at least that many, or the warm count, within the budget.
func (r *RemoteService) Want(n int) {
	defer r.lock()()
	r.wanted = max(n, 0)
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

// Delete deletes a pod's sandbox, paused or not. A lost or unknown pod is
// left alone.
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

// Pause has a held, running pod's sandbox paused. Its next incarnation is
// the first that may serve again: until the service lists it, a resume
// waits, so the incarnation being paused is never handed a task.
func (r *RemoteService) Pause(ctx context.Context, id PodID) error {
	unlock := r.lock()
	pd := r.pods[id]
	if pd == nil || pd.state != PodHeld {
		unlock()
		return fmt.Errorf("pod %s is not held and running", id)
	}
	pd.state, pd.askedAt, pd.calledAt, pd.serveGen = PodPausing, r.cfg.Now(), r.cfg.Now(), pd.gen+1
	unlock()
	if err := r.pauseRemote(ctx, id); err != nil {
		return err
	}
	r.log.Info("pod pausing", "pod", id)
	return nil
}

// Resume has a paused (or pausing) pod's sandbox resumed; the pod is held
// and running again once the service lists the next incarnation running.
// The service's answer comes through the listing, so Resume fails only for
// a pod it does not hold paused, or with ErrNoRoom when the budget has no
// room for its pod (a pausing pod keeps the room it takes). With no room
// but another pod pausing that no other resume waits for, the resume waits
// for that pause and takes its room.
func (r *RemoteService) Resume(ctx context.Context, id PodID) error {
	unlock := r.lock()
	pd := r.pods[id]
	switch {
	case pd == nil || pd.state == PodLost:
		unlock()
		return fmt.Errorf("pod %s is not held", id)
	case pd.state != PodPaused && pd.state != PodPausing:
		unlock()
		return nil
	}
	pausing := pd.state == PodPausing
	var after PodID
	if !pausing && !r.roomLocked() {
		if after = r.pausingFreeLocked(); after == "" {
			unlock()
			return ErrNoRoom
		}
		pausing = true // waits, as a pod resumed while it pauses does
	}
	pd.after = after
	// Resumed while still pausing, it keeps the room its pod still takes,
	// and is resumed by the first listing that shows it paused: no resume
	// was called yet, so its start timeout has not begun.
	pd.state, pd.askedAt, pd.calledAt = PodResuming, time.Time{}, time.Time{}
	if !pausing {
		pd.askedAt, pd.calledAt = r.cfg.Now(), r.cfg.Now()
	}
	unlock()
	if after != "" {
		r.log.Info("pod resuming once a pause frees its room", "pod", id, "after", after)
		return nil
	}
	r.log.Info("pod resuming", "pod", id)
	if !pausing {
		r.resumeRemote(ctx, id)
	}
	return nil
}

// roomLocked reports whether one more pod may run: the pods that run (all
// but the lost and the paused) and the creates under way leave room in the
// budget. Every pod start, create or resume, asks it under r.mu, so the
// budget holds however the starts interleave. Callers hold r.mu.
func (r *RemoteService) roomLocked() bool {
	n := r.creating
	for _, pd := range r.pods {
		if pd.state != PodLost && pd.state != PodPaused {
			n++
		}
	}
	return n < r.cfg.MaxPods
}

// pausingFreeLocked is the first pausing pod no resume waits for, empty when there
// is none. Callers hold r.mu.
func (r *RemoteService) pausingFreeLocked() PodID {
	taken := map[PodID]bool{}
	for _, pd := range r.pods {
		if pd.after != "" {
			taken[pd.after] = true
		}
	}
	var first *remotePod
	for _, pd := range r.pods {
		if pd.state == PodPausing && !taken[pd.id] && (first == nil || pd.seq < first.seq) {
			first = pd
		}
	}
	if first == nil {
		return ""
	}
	return first.id
}

// afterPausedLocked reports whether the room a waiting resume was promised
// is free: the pod it waits for is paused or gone, or, if that pod runs on
// after all, the budget has room beside the waiting pod itself. Callers
// hold r.mu.
func (r *RemoteService) afterPausedLocked(pd *remotePod) bool {
	q := r.pods[pd.after]
	if q == nil || q.state == PodPaused || q.state == PodLost {
		return true
	}
	if q.state == PodPausing {
		return false
	}
	n := r.creating
	for _, o := range r.pods {
		if o != pd && o.state != PodLost && o.state != PodPaused {
			n++
		}
	}
	return n < r.cfg.MaxPods
}

// MarkTask writes the task the sandbox runs into its metadata.
func (r *RemoteService) MarkTask(ctx context.Context, id PodID, task string) error {
	_, err := r.call(ctx, http.MethodPatch, "/sandboxes/"+url.PathEscape(string(id))+"/metadata", map[string]string{RemoteTaskKey: task}, nil, nil)
	return err
}

// Adopt takes over the sandboxes a previous run held, each in the state it
// wanted (the listings bring it there), and deletes the rest of this
// manager's.
func (r *RemoteService) Adopt(ctx context.Context, held []Held) error {
	remote, err := r.list(ctx)
	if err != nil {
		return err
	}
	want := map[PodID]Held{}
	for _, h := range held {
		want[h.ID] = h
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
		h, keep := want[PodID(id)]
		nonce := sb.Metadata[remoteNonceKey]
		if !keep || nonce == "" || sb.Status.State == remoteFailed || sb.Status.State == remoteStopping {
			drop = append(drop, PodID(id))
			continue
		}
		r.seq++
		ticket := r.ticketFor(nonce)
		pd := &remotePod{id: PodID(id), ticket: ticket, seq: r.seq, state: PodHeld, createdAt: sb.CreatedAt, readyAt: now,
			lifetime: sb.lifetime(), gen: sb.generation(), askedAt: now}
		pd.serveGen = pd.gen
		running := sb.Status.State == remoteRunning
		if running {
			pd.ranSince = sb.Status.LastTransitionAt
		}
		switch {
		case h.Paused && sb.Status.State == remotePaused:
			pd.state = PodPaused
		case h.Paused:
			pd.state, pd.serveGen = PodPausing, pd.gen+1
		case !running:
			pd.state, pd.serveGen = PodResuming, pd.gen+1
			if sb.Status.State != remoteResuming {
				pd.askedAt = time.Time{} // no resume called yet
			}
		}
		r.pods[PodID(id)] = pd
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

// info reports the pod. A resume waiting for another pod's pause reports
// paused, as its sandbox is: it reserves that pause's room (roomLocked
// counts it) but runs no pod yet.
func (pd *remotePod) info() PodInfo {
	state := pd.state
	if pd.state == PodResuming && pd.after != "" {
		state = PodPaused
	}
	return PodInfo{ID: pd.id, Label: string(pd.id), State: state, CreatedAt: pd.createdAt, LastSeen: pd.lastSeen, Reason: pd.reason}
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
