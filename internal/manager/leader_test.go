package manager_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"sandbox-manager/internal/manager"
)

// fakeElector is a leadership held by someone else until free is set. Its
// renewals answer renew, ok by default; while it is held, Leader names
// leader at addresses, and fails with readErr when that is set.
type fakeElector struct {
	mu        sync.Mutex
	free      bool
	renew     func(ctx context.Context) (bool, error)
	leader    string
	addresses map[string]string
	readErr   error
	recorded  map[string]string
	events    []string
}

func (e *fakeElector) Acquire(_ context.Context, _ time.Duration, addresses map[string]string) (int64, bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.readErr != nil {
		return 0, false, e.readErr
	}
	if !e.free {
		return 0, false, nil
	}
	e.free = false
	e.recorded = maps.Clone(addresses)
	e.events = append(e.events, "acquire")
	return 7, true, nil
}

func (e *fakeElector) Leader(context.Context) (string, map[string]string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.readErr != nil {
		return "", nil, e.readErr
	}
	return e.leader, maps.Clone(e.addresses), nil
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

// setFree frees the leadership: nobody leads.
func (e *fakeElector) setFree() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.free = true
	e.leader, e.addresses = "", nil
}

// setLeader has another replica lead, reached at addresses.
func (e *fakeElector) setLeader(name string, addresses map[string]string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.leader, e.addresses = name, addresses
}

func (e *fakeElector) setReadErr(err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.readErr = err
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
// for the pods' listener in front of a handler that answers "served: "
// and the request's body.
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
	// flushing, when set before the stop, holds the step-down's flush
	// until it is closed.
	flushing chan struct{}
}

const (
	testTTL      = 600 * time.Millisecond
	testDeadline = 300 * time.Millisecond
)

// newLeaderRig starts a follower reached at addresses, the leadership held
// by nobody until the test says.
func newLeaderRig(t *testing.T, addresses map[string]string) *leaderRig {
	t.Helper()
	r := &leaderRig{t: t, elector: &fakeElector{}, deposed: make(chan struct{}), takeOver: make(chan struct{}),
		running: make(chan context.Context, 1), result: make(chan error, 1)}
	r.replica = manager.NewReplica(manager.Leadership{Elector: r.elector, Addresses: addresses, TTL: testTTL,
		RenewInterval: 20 * time.Millisecond, RenewDeadline: testDeadline, RetryInterval: 10 * time.Millisecond},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.server = httptest.NewServer(r.replica.Gate(manager.ListenerPods, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		_, _ = io.WriteString(w, "served: "+string(body))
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
				if r.flushing != nil {
					<-r.flushing
				}
				return nil
			},
		})
	}()
	return r
}

// call sends a request to the replica and returns its answer's status and
// body.
func (r *leaderRig) call(method, path, body string, header http.Header) (int, string) {
	r.t.Helper()
	req, err := http.NewRequest(method, r.server.URL+path, strings.NewReader(body))
	if err != nil {
		r.t.Fatal(err)
	}
	maps.Copy(req.Header, header)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	got, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(got)
}

func (r *leaderRig) status(path string) int {
	r.t.Helper()
	s, _ := r.call(http.MethodGet, path, "", nil)
	return s
}

// readiness is the replica's /readyz: its status code and the status its
// body names ("served: " while it leads, the handler's own answer).
func (r *leaderRig) readiness() (int, map[string]any) {
	r.t.Helper()
	s, body := r.call(http.MethodGet, "/readyz", "", nil)
	if strings.HasPrefix(body, "served: ") {
		return s, map[string]any{"status": "leading"}
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		r.t.Fatalf("/readyz = %d %q: %v", s, body, err)
	}
	return s, got
}

// leading lets the takeover finish and waits until the replica serves; it
// returns the context its work runs under.
func (r *leaderRig) leading() context.Context {
	r.t.Helper()
	r.elector.setFree()
	close(r.takeOver)
	select {
	case ctx := <-r.running:
		eventually(r.t, "the replica to serve", func() bool { _, b := r.readiness(); return b["status"] == "leading" })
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

// A follower is Ready while nobody leads, takes over once the leadership is
// free, and stays Ready while it takes over; a pod's call meanwhile waits
// for the takeover, and is then served by this replica.
func TestAPodCallWaitsForTheTakeover(t *testing.T) {
	r := newLeaderRig(t, nil)
	eventually(t, "the follower to be Ready", func() bool { s, b := r.readiness(); return s == http.StatusOK && b["status"] == "follower" })
	if s := r.status("/healthz"); s != http.StatusOK {
		t.Fatalf("a follower's /healthz = %d, want 200", s)
	}
	if got := r.elector.seen(); len(got) != 0 {
		t.Fatalf("a follower did %v", got)
	}

	r.elector.setFree()
	eventually(t, "the takeover to start", func() bool { return slices.Contains(r.elector.seen(), "take over") })
	if s, b := r.readiness(); s != http.StatusOK || b["status"] != "taking over" {
		t.Fatalf("/readyz = %d %v while taking over, want 200 taking over", s, b)
	}
	type answer struct {
		status int
		body   string
	}
	served := make(chan answer, 1)
	go func() {
		s, b := r.call(http.MethodPost, "/api/daemon/register", "hello", nil)
		served <- answer{s, b}
	}()
	select {
	case a := <-served:
		t.Fatalf("a pod's call was answered %d while taking over, want it to wait", a.status)
	case <-time.After(3 * testTTL):
	}
	close(r.takeOver)
	<-r.running
	if a := <-served; a.status != http.StatusOK || a.body != "served: hello" {
		t.Fatalf("the pod's call that waited for the takeover = %d %q, want 200 served: hello", a.status, a.body)
	}
	if got, want := r.elector.seen(), []string{"acquire", "take over", "run"}; !slices.Equal(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
}

// Stopped, the leader stops serving and working, then writes what it
// changed last, then releases the leadership.
func TestAStoppedLeaderFlushesThenReleases(t *testing.T) {
	r := newLeaderRig(t, nil)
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
			r := newLeaderRig(t, nil)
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
			r := newLeaderRig(t, nil)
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
	r := newLeaderRig(t, nil)
	r.stop()
	if err := r.lead(); err != nil {
		t.Fatalf("Lead = %v", err)
	}
	if got := r.elector.seen(); len(got) != 0 {
		t.Fatalf("a stopped follower did %v", got)
	}
}
