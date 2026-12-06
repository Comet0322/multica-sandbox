// Command simpods stands in for the sandbox service in the load test
// (deploy/k8s/e2e/load.sh). Its sandboxes are simulated pods: no container and
// no Kubernetes pod, but a stock daemon in miniature that calls the manager
// with the sandbox's pod token, as a pod of the service's multica runtime
// would. So the manager runs unchanged (SANDBOX_SERVICE_URL pointing here):
// two replicas, the dispatch record in Postgres, a leader killed, and the
// simulated pods carry on through the failover because they live here, not
// in the manager.
//
// Each simulated pod lists the served workspaces, registers the claude
// runtime in each, heartbeats every 15 seconds, keeps a wake socket open and
// claims one task at a time when woken (and every few seconds otherwise). A
// task is reported started, runs for a while drawn from SIMPODS_DURATION in
// the agent's custom environment, and is reported completed, or failed at
// the rate SIMPODS_FAIL_RATE. Reports are sent again until the manager takes
// or refuses them, as the stock daemon does.
//
//	simpods -listen 127.0.0.1:18091 -key-file KEY -manager http://127.0.0.1:8796 -events events.jsonl
//
// The lifecycle API is the subset of the sandbox service's that the manager
// and deploy/k8s/e2e/lib.sh call, with the client key in OPEN-SANDBOX-API-KEY:
// POST /v1/sandboxes, GET /v1/sandboxes (metadata filter, pages),
// GET /v1/sandboxes/{id}, DELETE /v1/sandboxes/{id}, POST .../pause (the
// pod goes after -pause; Paused), POST .../resume (a new pod, the next
// generation, after -resume; Running), POST .../renew-expiration and
// PATCH .../metadata. A paused sandbox runs no pod and is not live. GET
// /stats (no key) counts the sandboxes. Every pod and task event goes to -events as one JSON
// line: create, ready, delete, claim, start, end, and the reports' answers.
//
// SIMPODS_DURATION is one of fixed:S, uniform:MIN:MAX, exp:MEAN or
// lognormal:MEDIAN:P95, in seconds; unset, a task runs 30 seconds.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
)

func main() {
	var (
		listen   = flag.String("listen", "127.0.0.1:18091", "lifecycle API address")
		keyFile  = flag.String("key-file", "", "file holding the client key the manager presents")
		manager  = flag.String("manager", "http://127.0.0.1:8796", "the manager's pod listener, as the pods reach it")
		start    = flag.Duration("start", 5*time.Second, "how long a simulated pod takes to start")
		poll     = flag.Duration("poll", 5*time.Second, "how often an idle pod claims without being woken")
		pauseT   = flag.Duration("pause", time.Second, "how long a pause takes until the pod is gone")
		resumeT  = flag.Duration("resume", 5*time.Second, "how long a resume takes until the new pod starts (a cold start and the restore; about 5s in kind)")
		events   = flag.String("events", "", "file the JSON lines of events are appended to (default stdout)")
		seed     = flag.Uint64("seed", 1, "seed of the task durations and failures")
		maxRetry = flag.Duration("report-retry", time.Hour, "how long a task report is sent again")
	)
	flag.Parse()
	key, err := os.ReadFile(*keyFile)
	if err != nil || strings.TrimSpace(string(key)) == "" {
		log.Fatalf("simpods: a client key is required (-key-file): %v", err)
	}
	out := io.Writer(os.Stdout)
	if *events != "" {
		f, err := os.OpenFile(*events, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			log.Fatalf("simpods: %v", err)
		}
		defer f.Close()
		out = f
	}
	s := newService(config{
		Key: strings.TrimSpace(string(key)), Manager: strings.TrimRight(*manager, "/"), Start: *start,
		PauseTime: *pauseT, ResumeTime: *resumeT, Poll: *poll, Seed: *seed, ReportRetry: *maxRetry, Events: out,
	})
	srv := &http.Server{Addr: *listen, Handler: s, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("simpods: %v", err)
		}
	}()
	log.Printf("simpods: serving on %s, pods call %s", *listen, *manager)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()
	s.stopAll()
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdown)
	st := s.stats()
	log.Printf("simpods: stopped; created %d, deleted %d, most live at once %d", st.Created, st.Deleted, st.MaxLive)
}

type config struct {
	Key     string
	Manager string
	Start   time.Duration
	// PauseTime and ResumeTime are how long a pause and a resume take.
	PauseTime, ResumeTime time.Duration
	Poll                  time.Duration
	Seed                  uint64
	ReportRetry           time.Duration
	Events                io.Writer
	// HTTP is the pods' client; nil means one with a minute's timeout, past
	// the 30 seconds a follower holds a request while no replica leads.
	HTTP *http.Client
}

// sandbox is one simulated pod and the sandbox the manager sees.
type sandbox struct {
	ID         string            `json:"id"`
	Status     sandboxStatus     `json:"status"`
	Metadata   map[string]string `json:"metadata"`
	Extensions map[string]string `json:"extensions"`
	CreatedAt  time.Time         `json:"createdAt"`

	ticket string
	cancel context.CancelFunc
}

type sandboxStatus struct {
	State   string `json:"state"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
}

type stats struct {
	Live    int `json:"live"`
	MaxLive int `json:"max_live"`
	Created int `json:"created"`
	Deleted int `json:"deleted"`
}

type service struct {
	cfg  config
	http *http.Client

	mu    sync.Mutex
	boxes map[string]*sandbox
	// byKey answers a create sent again with the same Idempotency-Key.
	byKey map[string]string
	seq   int
	st    stats
	rng   *rand.Rand
	out   *json.Encoder
}

func newService(cfg config) *service {
	if cfg.Poll <= 0 {
		cfg.Poll = 5 * time.Second
	}
	if cfg.ReportRetry <= 0 {
		cfg.ReportRetry = time.Hour
	}
	h := cfg.HTTP
	if h == nil {
		h = &http.Client{Timeout: time.Minute}
	}
	return &service{cfg: cfg, http: h, boxes: map[string]*sandbox{}, byKey: map[string]string{},
		rng: rand.New(rand.NewPCG(cfg.Seed, 0x5eed)), out: json.NewEncoder(cfg.Events)}
}

// event writes one JSON line: the time, the event and its fields.
func (s *service) event(ev string, kv ...any) {
	line := map[string]any{"t": float64(time.Now().UnixMicro()) / 1e6, "ev": ev}
	for i := 0; i+1 < len(kv); i += 2 {
		line[kv[i].(string)] = kv[i+1]
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.out.Encode(line)
}

func (s *service) stats() stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st
}

func (s *service) stopAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, b := range s.boxes {
		b.cancel()
	}
}

func (s *service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/stats" {
		writeJSON(w, http.StatusOK, s.stats())
		return
	}
	if r.Header.Get("OPEN-SANDBOX-API-KEY") != s.cfg.Key {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "unknown client key"})
		return
	}
	rest, ok := strings.CutPrefix(r.URL.Path, "/v1/sandboxes")
	switch {
	case !ok:
		http.NotFound(w, r)
	case rest == "" && r.Method == http.MethodPost:
		s.create(w, r)
	case rest == "" && r.Method == http.MethodGet:
		s.list(w, r)
	case strings.HasPrefix(rest, "/") && r.Method == http.MethodGet:
		s.mu.Lock()
		b := s.boxes[rest[1:]]
		var view sandbox
		if b != nil {
			view = *b
		}
		s.mu.Unlock()
		if b == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"message": "no such sandbox"})
			return
		}
		writeJSON(w, http.StatusOK, view)
	case strings.HasPrefix(rest, "/") && r.Method == http.MethodDelete:
		s.delete(w, rest[1:])
	case strings.HasPrefix(rest, "/") && strings.Count(rest, "/") == 2:
		id, action, _ := strings.Cut(rest[1:], "/")
		s.act(w, r, id, action)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *service) create(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Env      map[string]string `json:"env"`
		Metadata map[string]string `json:"metadata"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil || req.Env["SANDBOX_POD_TOKEN"] == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "a create needs env.SANDBOX_POD_TOKEN"})
		return
	}
	idem := r.Header.Get("Idempotency-Key")
	s.mu.Lock()
	if id, ok := s.byKey[idem]; ok && idem != "" {
		view := *s.boxes[id]
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, view)
		return
	}
	s.seq++
	ctx, cancel := context.WithCancel(context.Background())
	b := &sandbox{ID: fmt.Sprintf("sim-%04d", s.seq), Status: sandboxStatus{State: "Pending"}, Metadata: req.Metadata,
		Extensions: map[string]string{"generation": "1"}, CreatedAt: time.Now().UTC(), ticket: req.Env["SANDBOX_POD_TOKEN"], cancel: cancel}
	s.boxes[b.ID] = b
	if idem != "" {
		s.byKey[idem] = b.ID
	}
	s.st.Created++
	s.st.Live++
	s.st.MaxLive = max(s.st.MaxLive, s.st.Live)
	live := s.st.Live
	view := *b
	s.mu.Unlock()
	s.event("create", "pod", b.ID, "live", live)
	go s.runPod(ctx, b, s.cfg.Start)
	writeJSON(w, http.StatusOK, view)
}

// act serves a sandbox's pause, resume, renew-expiration and metadata
// patch.
func (s *service) act(w http.ResponseWriter, r *http.Request, id, action string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.boxes[id]
	if b == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "no such sandbox"})
		return
	}
	switch {
	case action == "renew-expiration" && r.Method == http.MethodPost:
		writeJSON(w, http.StatusOK, map[string]string{"expiresAt": time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)})
	case action == "metadata" && r.Method == http.MethodPatch:
		var patch map[string]*string
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&patch)
		for k, v := range patch {
			if v == nil {
				delete(b.Metadata, k)
			} else {
				b.Metadata[k] = *v
			}
		}
		writeJSON(w, http.StatusOK, *b)
	case action == "pause" && r.Method == http.MethodPost:
		switch b.Status.State {
		case "Pausing", "Paused":
		case "Running":
			b.Status = sandboxStatus{State: "Pausing"}
			go s.finishPause(b)
		default:
			writeJSON(w, http.StatusConflict, map[string]string{"message": "a " + b.Status.State + " sandbox cannot pause"})
			return
		}
		w.WriteHeader(http.StatusAccepted)
	case action == "resume" && r.Method == http.MethodPost:
		switch b.Status.State {
		case "Resuming", "Running":
		case "Paused":
			gen, _ := strconv.Atoi(b.Extensions["generation"])
			b.Extensions["generation"] = strconv.Itoa(gen + 1)
			b.Status = sandboxStatus{State: "Resuming"}
			ctx, cancel := context.WithCancel(context.Background())
			b.cancel = cancel
			s.st.Live++
			s.st.MaxLive = max(s.st.MaxLive, s.st.Live)
			go s.event("resume", "pod", b.ID, "generation", gen+1)
			go s.runPod(ctx, b, s.cfg.ResumeTime)
		default:
			writeJSON(w, http.StatusConflict, map[string]string{"message": "a " + b.Status.State + " sandbox cannot resume"})
			return
		}
		w.WriteHeader(http.StatusAccepted)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// finishPause lets the pausing sandbox's pod go after the pause time.
func (s *service) finishPause(b *sandbox) {
	time.Sleep(s.cfg.PauseTime)
	s.mu.Lock()
	if s.boxes[b.ID] != b || b.Status.State != "Pausing" {
		s.mu.Unlock()
		return
	}
	b.cancel()
	b.Status = sandboxStatus{State: "Paused"}
	s.st.Live--
	live := s.st.Live
	s.mu.Unlock()
	s.event("pause", "pod", b.ID, "live", live)
}

func (s *service) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	want, _ := url.ParseQuery(q.Get("metadata"))
	size, _ := strconv.Atoi(q.Get("pageSize"))
	page, _ := strconv.Atoi(q.Get("page"))
	size, page = max(size, 1), max(page, 1)
	if q.Get("pageSize") == "" {
		size = 200
	}
	s.mu.Lock()
	var items []sandbox
	for _, b := range s.boxes {
		match := true
		for k := range want {
			if b.Metadata[k] != want.Get(k) {
				match = false
			}
		}
		if match {
			items = append(items, *b)
		}
	}
	s.mu.Unlock()
	sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	from, to := min((page-1)*size, len(items)), min(page*size, len(items))
	writeJSON(w, http.StatusOK, map[string]any{
		"items":      append([]sandbox{}, items[from:to]...),
		"pagination": map[string]any{"page": page, "pageSize": size, "hasNextPage": to < len(items)},
	})
}

func (s *service) delete(w http.ResponseWriter, id string) {
	s.mu.Lock()
	b := s.boxes[id]
	if b != nil {
		delete(s.boxes, id)
		s.st.Deleted++
		if b.Status.State != "Paused" {
			s.st.Live--
		}
	}
	live := s.st.Live
	s.mu.Unlock()
	if b == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "no such sandbox"})
		return
	}
	b.cancel()
	s.event("delete", "pod", id, "live", live)
	w.WriteHeader(http.StatusNoContent)
}

func (s *service) setState(id, state string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b := s.boxes[id]; b != nil {
		b.Status.State = state
	}
}

// draw is a task's run time and whether it fails, from the agent's custom
// environment.
func (s *service) draw(env map[string]string) (time.Duration, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, err := drawDuration(env["SIMPODS_DURATION"], s.rng)
	if err != nil {
		d = 30 * time.Second
	}
	rate, _ := strconv.ParseFloat(env["SIMPODS_FAIL_RATE"], 64)
	return d, s.rng.Float64() < rate
}

// drawDuration draws from spec: fixed:S, uniform:MIN:MAX, exp:MEAN or
// lognormal:MEDIAN:P95, in seconds.
func drawDuration(spec string, rng *rand.Rand) (time.Duration, error) {
	if spec == "" {
		return 30 * time.Second, nil
	}
	parts := strings.Split(spec, ":")
	nums := make([]float64, 0, len(parts)-1)
	for _, p := range parts[1:] {
		v, err := strconv.ParseFloat(p, 64)
		if err != nil || v < 0 {
			return 0, fmt.Errorf("bad duration spec %q", spec)
		}
		nums = append(nums, v)
	}
	var secs float64
	switch {
	case parts[0] == "fixed" && len(nums) == 1:
		secs = nums[0]
	case parts[0] == "uniform" && len(nums) == 2 && nums[0] <= nums[1]:
		secs = nums[0] + rng.Float64()*(nums[1]-nums[0])
	case parts[0] == "exp" && len(nums) == 1:
		secs = rng.ExpFloat64() * nums[0]
	case parts[0] == "lognormal" && len(nums) == 2 && nums[0] > 0 && nums[1] >= nums[0]:
		// The 95th percentile is 1.645 standard deviations above the median.
		sigma := math.Log(nums[1]/nums[0]) / 1.6449
		secs = nums[0] * math.Exp(sigma*rng.NormFloat64())
	default:
		return 0, fmt.Errorf("bad duration spec %q", spec)
	}
	return time.Duration(secs * float64(time.Second)), nil
}

// ---- a simulated pod's daemon ------------------------------------------------

type pod struct {
	s      *service
	id     string
	ticket string
	// runtimes are the claude runtime IDs the manager answered each
	// workspace's registration with.
	mu       sync.Mutex
	runtimes map[string]string
	wake     chan struct{}
}

func (s *service) runPod(ctx context.Context, b *sandbox, start time.Duration) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(start):
	}
	s.setState(b.ID, "Running")
	p := &pod{s: s, id: b.ID, ticket: b.ticket, runtimes: map[string]string{},
		wake: make(chan struct{}, 1)}
	p.registerAll(ctx)
	s.event("ready", "pod", p.id, "workspaces", len(p.runtimeIDs()))
	go p.wakeLoop(ctx)
	go p.heartbeatLoop(ctx)
	p.claimLoop(ctx)
}

// call sends one request to the manager as the pod; it returns the status,
// 0 on a network error.
func (p *pod) call(ctx context.Context, method, path string, body, out any) (int, error) {
	var rd io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, p.s.cfg.Manager+path, rd)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+p.ticket)
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.s.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode/100 != 2 {
		return resp.StatusCode, fmt.Errorf("%s %s: HTTP %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if out != nil {
		return resp.StatusCode, json.Unmarshal(raw, out)
	}
	return resp.StatusCode, nil
}

// pause waits d, or less when ctx ends; it reports whether ctx is still live.
func pause(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// registerAll registers the claude runtime in every served workspace, trying
// until the manager answers.
func (p *pod) registerAll(ctx context.Context) {
	for ctx.Err() == nil {
		var list []struct {
			ID string `json:"id"`
		}
		if _, err := p.call(ctx, http.MethodGet, "/api/daemon/workspaces", nil, &list); err != nil {
			pause(ctx, 2*time.Second)
			continue
		}
		for _, ws := range list {
			p.register(ctx, ws.ID)
		}
		return
	}
}

func (p *pod) register(ctx context.Context, workspace string) {
	req := map[string]any{
		"workspace_id": workspace, "daemon_id": "simpods", "device_name": p.id, "cli_version": "simpods",
		"runtimes": []map[string]string{{"name": "Claude", "type": "claude", "version": "simpods", "status": "online"}},
	}
	var resp struct {
		Runtimes []struct {
			ID string `json:"id"`
		} `json:"runtimes"`
	}
	if _, err := p.call(ctx, http.MethodPost, "/api/daemon/register", req, &resp); err != nil || len(resp.Runtimes) == 0 {
		p.s.event("register_failed", "pod", p.id, "workspace", workspace, "error", fmt.Sprint(err))
		return
	}
	p.mu.Lock()
	p.runtimes[workspace] = resp.Runtimes[0].ID
	p.mu.Unlock()
}

func (p *pod) runtimeIDs() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	ids := make([]string, 0, len(p.runtimes))
	for _, id := range p.runtimes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func (p *pod) workspaceOf(runtime string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	for ws, id := range p.runtimes {
		if id == runtime {
			return ws
		}
	}
	return ""
}

func signal1(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

// heartbeatLoop heartbeats every runtime every 15 seconds; a runtime the
// manager does not know (404) is registered again, as the stock daemon does.
func (p *pod) heartbeatLoop(ctx context.Context) {
	for pause(ctx, 15*time.Second) {
		for _, id := range p.runtimeIDs() {
			code, _ := p.call(ctx, http.MethodPost, "/api/daemon/heartbeat", map[string]any{"runtime_id": id}, nil)
			if code == http.StatusNotFound {
				if ws := p.workspaceOf(id); ws != "" {
					p.register(ctx, ws)
				}
			}
		}
	}
}

// wakeLoop keeps the wake socket open: a task hint wakes the claim loop, a
// change of workspaces makes the pod register again.
func (p *pod) wakeLoop(ctx context.Context) {
	u := "ws" + strings.TrimPrefix(p.s.cfg.Manager, "http") + "/api/daemon/ws"
	for ctx.Err() == nil {
		hdr := http.Header{"Authorization": {"Bearer " + p.ticket}}
		conn, _, err := websocket.DefaultDialer.DialContext(ctx, u, hdr)
		if err != nil {
			pause(ctx, 2*time.Second)
			continue
		}
		stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
		for {
			_, msg, err := conn.ReadMessage()
			if err != nil {
				break
			}
			var m struct {
				Type string `json:"type"`
			}
			_ = json.Unmarshal(msg, &m)
			switch m.Type {
			case "daemon:task_available":
				signal1(p.wake)
			case "daemon:workspaces_changed":
				p.registerAll(ctx)
			}
		}
		stop()
		_ = conn.Close()
		pause(ctx, time.Second)
	}
}

// claimLoop claims one task at a time, when woken or every poll interval,
// and runs it.
func (p *pod) claimLoop(ctx context.Context) {
	t := time.NewTicker(p.s.cfg.Poll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-p.wake:
		case <-t.C:
		}
		ids := p.runtimeIDs()
		if len(ids) == 0 {
			continue
		}
		var resp struct {
			Tasks []json.RawMessage `json:"tasks"`
		}
		code, err := p.call(ctx, http.MethodPost, "/api/daemon/tasks/claim",
			map[string]any{"daemon_id": "simpods", "runtime_ids": ids, "max_tasks": 1}, &resp)
		if code == http.StatusNotFound {
			p.registerAll(ctx)
			continue
		}
		if err != nil || len(resp.Tasks) == 0 {
			continue
		}
		p.runTask(ctx, resp.Tasks[0])
		signal1(p.wake) // a task placed meanwhile waits for the next claim
	}
}

type task struct {
	ID          string `json:"id"`
	RuntimeID   string `json:"runtime_id"`
	IssueID     string `json:"issue_id"`
	WorkspaceID string `json:"workspace_id"`
	Agent       *struct {
		CustomEnv map[string]string `json:"custom_env"`
	} `json:"agent"`
}

func (p *pod) runTask(ctx context.Context, raw json.RawMessage) {
	var t task
	if err := json.Unmarshal(raw, &t); err != nil || t.ID == "" {
		p.s.event("bad_task", "pod", p.id, "error", fmt.Sprint(err))
		return
	}
	var env map[string]string
	if t.Agent != nil {
		env = t.Agent.CustomEnv
	}
	d, fail := p.s.draw(env)
	p.s.event("claim", "pod", p.id, "task", t.ID, "workspace", t.WorkspaceID, "issue", t.IssueID)
	// The stock daemon retries its start report for a few seconds; a follower
	// holds the request through a failover, so a minute covers it.
	if code := p.report(ctx, t.ID, "start", map[string]any{"capabilities": []string{}}, time.Minute); code/100 != 2 {
		p.s.event("start_refused", "pod", p.id, "task", t.ID, "code", code)
		return
	}
	p.s.event("start", "pod", p.id, "task", t.ID, "workspace", t.WorkspaceID, "issue", t.IssueID, "planned_s", d.Seconds())
	if !pause(ctx, d) {
		p.s.event("killed", "pod", p.id, "task", t.ID)
		return
	}
	action, body := "complete", map[string]any{"output": "simulated by simpods"}
	if fail {
		action, body = "fail", map[string]any{"error": "simulated failure (simpods)"}
	}
	code := p.report(ctx, t.ID, action, body, p.s.cfg.ReportRetry)
	p.s.event("end", "pod", p.id, "task", t.ID, "action", action, "code", code)
}

// report sends a task report until the manager takes it (2xx) or refuses it
// (4xx other than 429), or retry passes; it returns the last status, 0 when
// none came.
func (p *pod) report(ctx context.Context, taskID, action string, body any, retry time.Duration) int {
	deadline := time.Now().Add(retry)
	for {
		code, _ := p.call(ctx, http.MethodPost, "/api/daemon/tasks/"+url.PathEscape(taskID)+"/"+action, body, nil)
		if code/100 == 2 || (code/100 == 4 && code != http.StatusTooManyRequests) {
			return code
		}
		if time.Now().After(deadline) || !pause(ctx, 2*time.Second) {
			return code
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
