package manager_test

// The harness on the sandbox service: the manager takes its pods from a fake
// of the sandbox service's lifecycle API (sandboxtest), and each simulated pod
// presents the pod token the service put in its sandbox's environment. A pod
// here is a sandbox there, and its ID is the sandbox's.

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"sandbox-manager/internal/manager"
	"sandbox-manager/internal/multica"
	"sandbox-manager/internal/sandbox"
	"sandbox-manager/internal/sandbox/sandboxtest"
)

// harnessTicketKey derives the pod tokens of the harness's managers. It is
// the same for every manager of a world, so a restarted one knows the tokens
// of the pods it takes over.
var harnessTicketKey = []byte("harness-pod-token-key-0123456789")

// serviceWorld is what outlives one manager: the sandbox service, the
// Multica server and the store of the dispatch record.
type serviceWorld struct {
	t        *testing.T
	svc      *sandboxtest.Service
	upstream *fakeMultica
	store    *memStore
}

func newServiceWorld(t *testing.T) *serviceWorld {
	t.Helper()
	return &serviceWorld{t: t, svc: sandboxtest.New(t), upstream: newFakeMultica(t), store: newMemStore()}
}

// manager starts a manager on the world, as the command line does: it takes
// over the pods a previous one left, finds its workspaces, then runs its pod
// side. Its stop ends it.
func (w *serviceWorld) manager(warm, maxPods int, opts ...func(*manager.Config)) *harness {
	w.t.Helper()
	cfg := manager.Config{MulticaURL: w.upstream.URL, PAT: harnessPAT, Pool: multica.Machine{Name: "Test Pool"}, Store: w.store}
	for _, opt := range opts {
		opt(&cfg)
	}
	h := startManager(w.t, w.svc, cfg, warm, maxPods, func(ctx context.Context, m *manager.Manager) error {
		_, err := m.Sync(ctx)
		return err
	})
	h.upstream = w.upstream
	return h
}

// startManager starts a manager with cfg on the sandbox service f, which
// keeps warm pods within maxPods: it takes over the pods a previous one left,
// finds its workspaces with serve, then runs its pod side. Its stop ends it.
func startManager(t *testing.T, f *sandboxtest.Service, cfg manager.Config, warm, maxPods int, serve func(context.Context, *manager.Manager) error) *harness {
	t.Helper()
	cfg.Remote = &sandbox.RemoteConfig{
		URL: f.URL, ServiceTicket: sandboxtest.Key, Runtime: "multica", Instance: t.Name(),
		WarmPods: warm, MaxPods: maxPods, PollInterval: 5 * time.Millisecond,
		// Tests move the clock by hours; a pod that has not called in yet
		// must not time out meanwhile.
		StartTimeout: 1000 * time.Hour,
	}
	cfg.TicketKey = harnessTicketKey
	logs, audit := &syncBuffer{}, &syncBuffer{}
	cfg.AuditLog = audit
	if cfg.Store == nil {
		cfg.Store = newMemStore()
	}
	m, err := manager.New(cfg, slog.New(slog.NewTextHandler(logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	// The clock is the test's before anything runs: the service skips a
	// sandbox that vanished within seconds of its create, so a test that
	// loses a pod moves the clock on.
	clock := &testClock{}
	m.SetNow(clock.now)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := m.Restore(ctx); err != nil {
		t.Fatal(err)
	}
	if err := serve(ctx, m); err != nil {
		t.Fatal(err)
	}
	go m.RunPods(ctx)
	stop := func() {
		cancel()
		if err := m.Flush(context.Background()); err != nil {
			t.Errorf("write the dispatch record as the manager stops: %v", err)
		}
	}
	h := &harness{t: t, pool: m, logs: logs, audit: audit, svc: f, clock: clock, stop: stop, adopted: map[string]bool{}}
	h.podAPI = httptest.NewServer(m.PodHandler())
	h.admin = httptest.NewServer(m.AdminHandler())
	t.Cleanup(h.podAPI.Close)
	t.Cleanup(h.admin.Close)
	return h
}

// testRemote is a client of a sandbox service, for a manager that is only
// built: it is set as Config.Remote with Config.TicketKey harnessTicketKey.
func testRemote() *sandbox.RemoteConfig {
	return &sandbox.RemoteConfig{URL: "http://127.0.0.1:1", ServiceTicket: sandboxtest.Key, Runtime: "multica"}
}

// adopt plays the daemon of a sandbox the service created, with its pod
// token.
func (h *harness) adopt(sb sandboxtest.Sandbox) *simPod {
	h.t.Helper()
	transport := &http.Transport{}
	h.t.Cleanup(transport.CloseIdleConnections)
	p := &simPod{h: h, name: sb.ID, id: sb.ID, client: &http.Client{Transport: transport, Timeout: 10 * time.Second}}
	p.ticket = sb.Env[sandbox.PodTicketEnv]
	if p.ticket == "" {
		h.t.Fatalf("sandbox %s has no pod token", sb.ID)
	}
	return p
}

// losePod has the service fail the pod's sandbox with message, as it does
// when the pod is lost. The manager skips a sandbox that vanishes within five
// seconds of its create, so the clock moves on first.
func (h *harness) losePod(p *simPod, message string) {
	h.t.Helper()
	h.clock.advance(10 * time.Second)
	h.svc.Fail(p.id, message)
}

// startedPods waits for n pods and starts their daemons.
func (h *harness) startedPods(n int) []*simPod {
	h.t.Helper()
	eventually(h.t, "the warm pods", func() bool { return len(h.svc.Sandboxes()) >= n })
	var out []*simPod
	for range n {
		p := h.newPod("")
		p.start()
		out = append(out, p)
	}
	return out
}

// runTask claims a queued task and returns the pod that picked it up. A
// paused pod the task was placed on is resumed first and is handed nothing
// until the service lists its new generation as running, so the pods are
// polled until one picks it up.
func (h *harness) runTask(id string, pods []*simPod) *simPod {
	h.t.Helper()
	var got *simPod
	eventually(h.t, "a pod to pick up "+id, func() bool {
		h.dispatch()
		for _, p := range pods {
			if slices.Contains(p.pollBatch(), id) {
				got = p
				return true
			}
		}
		return false
	})
	return got
}

// enqueueIssue adds a task of the given issue.
func (f *fakeMultica) enqueueIssue(id, issue string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queue = append(f.queue, map[string]any{
		"id": id, "agent_id": "agent-1", "runtime_id": "runtime-a",
		"workspace_id": harnessWorkspaceID, "issue_id": issue,
	})
}
