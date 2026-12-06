package manager_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"sandbox-manager/internal/manager"
)

// fakeElector is a leadership held by someone else until free is set. Its
// renewals answer renew, ok by default.
type fakeElector struct {
	mu     sync.Mutex
	free   bool
	renew  func(ctx context.Context) (bool, error)
	events []string
}

func (e *fakeElector) Acquire(context.Context, time.Duration) (int64, bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.free {
		return 0, false, nil
	}
	e.free = false
	e.events = append(e.events, "acquire")
	return 7, true, nil
}

func (e *fakeElector) Renew(ctx context.Context, _ time.Duration) (bool, error) {
	e.mu.Lock()
	renew := e.renew
	e.mu.Unlock()
	if renew == nil {
		return true, nil
	}
	return renew(ctx)
}

func (e *fakeElector) Release(context.Context) error {
	e.record("release")
	return nil
}

func (e *fakeElector) record(event string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.events = append(e.events, event)
}

func (e *fakeElector) setFree() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.free = true
}

func (e *fakeElector) setRenew(f func(ctx context.Context) (bool, error)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.renew = f
}

func (e *fakeElector) seen() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.events)
}

// leaderRig runs a replica on a fake elector with short timings, its gate
// in front of a handler that answers 200.
type leaderRig struct {
	t        *testing.T
	elector  *fakeElector
	replica  *manager.Replica
	server   *httptest.Server
	deposed  chan struct{}
	takeOver chan struct{} // closed to let the takeover finish
	running  chan context.Context
	stop     context.CancelFunc
	result   chan error
}

const (
	testTTL      = 600 * time.Millisecond
	testDeadline = 300 * time.Millisecond
)

func newLeaderRig(t *testing.T) *leaderRig {
	t.Helper()
	r := &leaderRig{t: t, elector: &fakeElector{}, deposed: make(chan struct{}), takeOver: make(chan struct{}),
		running: make(chan context.Context, 1), result: make(chan error, 1)}
	r.replica = manager.NewReplica(manager.Leadership{Elector: r.elector, TTL: testTTL,
		RenewInterval: 20 * time.Millisecond, RenewDeadline: testDeadline, RetryInterval: 10 * time.Millisecond},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.server = httptest.NewServer(r.replica.Gate(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "served")
	})))
	t.Cleanup(r.server.Close)
	ctx, cancel := context.WithCancel(context.Background())
	r.stop = cancel
	t.Cleanup(cancel)
	go func() {
		r.result <- r.replica.Lead(ctx, manager.Term{
			TakeOver: func(ctx context.Context) error {
				r.elector.record("take over")
				select {
				case <-r.takeOver:
				case <-ctx.Done():
				}
				return nil
			},
			Run: func(ctx context.Context) {
				r.elector.record("run")
				r.running <- ctx
				<-ctx.Done()
			},
			Deposed: r.deposed,
			Stop: func(context.Context) error {
				r.elector.record("flush")
				return nil
			},
		})
	}()
	return r
}

func (r *leaderRig) status(path string) int {
	r.t.Helper()
	resp, err := http.Get(r.server.URL + path)
	if err != nil {
		r.t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

// leading lets the takeover finish and waits until the replica serves; it
// returns the context its work runs under.
func (r *leaderRig) leading() context.Context {
	r.t.Helper()
	r.elector.setFree()
	close(r.takeOver)
	select {
	case ctx := <-r.running:
		eventually(r.t, "the replica to serve", func() bool { return r.status("/readyz") == http.StatusOK })
		return ctx
	case <-time.After(5 * time.Second):
		r.t.Fatal("the replica never led")
		return nil
	}
}

func (r *leaderRig) lead() error {
	r.t.Helper()
	select {
	case err := <-r.result:
		return err
	case <-time.After(5 * time.Second):
		r.t.Fatal("Lead did not return")
		return nil
	}
}

// A follower serves nothing but its liveness, and does not take over while
// another replica leads; once the leadership is free it takes over, and
// serves only once it has.
func TestAFollowerServesNothingUntilItHasTakenOver(t *testing.T) {
	r := newLeaderRig(t)
	time.Sleep(50 * time.Millisecond)
	if s := r.status("/readyz"); s != http.StatusServiceUnavailable {
		t.Fatalf("a follower's /readyz = %d, want 503", s)
	}
	if s := r.status("/api/daemon/heartbeat"); s != http.StatusServiceUnavailable {
		t.Fatalf("a follower served a pod: %d", s)
	}
	if s := r.status("/healthz"); s != http.StatusOK {
		t.Fatalf("a follower's /healthz = %d, want 200", s)
	}
	if got := r.elector.seen(); len(got) != 0 {
		t.Fatalf("a follower did %v", got)
	}

	r.elector.setFree()
	eventually(t, "the takeover to start", func() bool { return slices.Contains(r.elector.seen(), "take over") })
	time.Sleep(50 * time.Millisecond)
	if s := r.status("/readyz"); s != http.StatusServiceUnavailable {
		t.Fatalf("/readyz = %d while taking over, want 503", s)
	}
	// A pod's call meanwhile waits for the takeover, and is served.
	served := make(chan int, 1)
	go func() {
		resp, err := http.Get(r.server.URL + "/api/daemon/register")
		if err != nil {
			served <- 0
			return
		}
		resp.Body.Close()
		served <- resp.StatusCode
	}()
	select {
	case s := <-served:
		t.Fatalf("a pod's call was answered %d while taking over, want it to wait", s)
	case <-time.After(50 * time.Millisecond):
	}
	close(r.takeOver)
	<-r.running
	if s := <-served; s != http.StatusOK {
		t.Fatalf("the pod's call that waited for the takeover = %d, want 200", s)
	}
	eventually(t, "the leader to serve", func() bool { return r.status("/readyz") == http.StatusOK })
	if got, want := r.elector.seen(), []string{"acquire", "take over", "run"}; !slices.Equal(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
}

// Stopped, the leader stops serving and working, then writes what it
// changed last, then releases the leadership.
func TestAStoppedLeaderFlushesThenReleases(t *testing.T) {
	r := newLeaderRig(t)
	work := r.leading()
	r.stop()
	if err := r.lead(); err != nil {
		t.Fatalf("Lead = %v, want nil when stopped", err)
	}
	if work.Err() == nil {
		t.Fatal("the work runs on after Lead returned")
	}
	if s := r.status("/readyz"); s != http.StatusServiceUnavailable {
		t.Fatalf("/readyz = %d after stepping down", s)
	}
	if got, want := r.elector.seen(), []string{"acquire", "take over", "run", "flush", "release"}; !slices.Equal(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
}

// A renewal that finds another replica leading, or a write fenced by the
// dispatch record, stops the leader at once; it neither writes nor releases
// what is no longer its own.
func TestADeposedLeaderStopsAtOnce(t *testing.T) {
	for name, depose := range map[string]func(r *leaderRig){
		"by a renewal": func(r *leaderRig) {
			r.elector.setRenew(func(context.Context) (bool, error) { return false, nil })
		},
		"by a fenced write": func(r *leaderRig) { close(r.deposed) },
	} {
		t.Run(name, func(t *testing.T) {
			r := newLeaderRig(t)
			work := r.leading()
			depose(r)
			if err := r.lead(); !errors.Is(err, manager.ErrLeadershipLost) {
				t.Fatalf("Lead = %v, want ErrLeadershipLost", err)
			}
			if work.Err() == nil {
				t.Fatal("the work runs on")
			}
			if s := r.status("/readyz"); s != http.StatusServiceUnavailable {
				t.Fatalf("/readyz = %d after being deposed", s)
			}
			if got, want := r.elector.seen(), []string{"acquire", "take over", "run"}; !slices.Equal(got, want) {
				t.Fatalf("events = %v, want %v: no flush, no release", got, want)
			}
		})
	}
}

// A leader that cannot renew, whether its renewals fail or hang, stops on
// its own clock at the renew deadline, before the TTL could let another
// replica in; it does not write, and tries to release.
func TestALeaderThatCannotRenewStopsBeforeTheTTL(t *testing.T) {
	for name, renew := range map[string]func(ctx context.Context) (bool, error){
		"failing": func(context.Context) (bool, error) { return false, errors.New("connection refused") },
		"hanging": func(ctx context.Context) (bool, error) { <-ctx.Done(); return false, ctx.Err() },
	} {
		t.Run(name, func(t *testing.T) {
			r := newLeaderRig(t)
			work := r.leading()
			// From the last renewal that succeeded.
			since := time.Now()
			r.elector.setRenew(renew)
			select {
			case <-work.Done():
			case <-time.After(testTTL):
				t.Fatal("the leader still works when its TTL ran out")
			}
			took := time.Since(since)
			if s := r.status("/readyz"); s != http.StatusServiceUnavailable {
				t.Fatalf("/readyz = %d once stopped", s)
			}
			if err := r.lead(); !errors.Is(err, manager.ErrLeadershipLost) {
				t.Fatalf("Lead = %v, want ErrLeadershipLost", err)
			}
			if took < testDeadline-50*time.Millisecond || took >= testTTL {
				t.Fatalf("stopped %s after the last renewal, want about the %s deadline, before the %s TTL", took, testDeadline, testTTL)
			}
			if got, want := r.elector.seen(), []string{"acquire", "take over", "run", "release"}; !slices.Equal(got, want) {
				t.Fatalf("events = %v, want %v", got, want)
			}
		})
	}
}

// Stopped before it ever leads, a follower returns at once.
func TestAStoppedFollowerReturns(t *testing.T) {
	r := newLeaderRig(t)
	r.stop()
	if err := r.lead(); err != nil {
		t.Fatalf("Lead = %v", err)
	}
	if got := r.elector.seen(); len(got) != 0 {
		t.Fatalf("a stopped follower did %v", got)
	}
}
