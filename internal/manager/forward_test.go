package manager_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"sandbox-manager/internal/manager"
)

// fakeLeader is the replica that leads, as a follower forwards to it: it
// answers "leader: " and the body, echoes a websocket's bytes, and records
// what it was sent.
type fakeLeader struct {
	*httptest.Server
	mu   sync.Mutex
	seen []*http.Request
	// notLeader makes it answer as a replica that does not lead.
	notLeader bool
}

func newFakeLeader(t *testing.T) *fakeLeader {
	t.Helper()
	l := &fakeLeader{}
	l.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		l.mu.Lock()
		l.seen = append(l.seen, req.Clone(req.Context()))
		notLeader := l.notLeader
		l.mu.Unlock()
		if notLeader {
			w.Header().Set("Sandbox-Manager-Not-Leader", "1")
			http.Error(w, "stepping down", http.StatusServiceUnavailable)
			return
		}
		if req.Header.Get("Upgrade") == "websocket" {
			conn, buf, err := http.NewResponseController(w).Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			_, _ = buf.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
			_ = buf.Flush()
			_, _ = io.Copy(conn, buf)
			return
		}
		body, _ := io.ReadAll(req.Body)
		_, _ = io.WriteString(w, "leader: "+string(body))
	}))
	t.Cleanup(l.Close)
	return l
}

func (l *fakeLeader) addr() string { return strings.TrimPrefix(l.URL, "http://") }

func (l *fakeLeader) requests() []*http.Request {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]*http.Request(nil), l.seen...)
}

func (l *fakeLeader) setNotLeader(v bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.notLeader = v
}

// following starts a follower of the leader replica-a reached at leader,
// and waits until it is Ready and names it.
func following(t *testing.T, leader string) *leaderRig {
	t.Helper()
	r := newLeaderRig(t, map[string]string{manager.ListenerPods: "127.0.0.1:1"})
	r.elector.setLeader("replica-a", map[string]string{manager.ListenerPods: leader})
	eventually(t, "the follower to name its leader", func() bool {
		s, b := r.readiness()
		return s == http.StatusOK && b["status"] == "follower" && b["leader"] == "replica-a"
	})
	return r
}

// A follower is Ready, and serves a pod's call and its wake socket by
// forwarding them to the leader, unchanged but for the mark that they were
// forwarded; it does not take over.
func TestAFollowerIsReadyAndForwardsToTheLeader(t *testing.T) {
	leader := newFakeLeader(t)
	r := following(t, leader.addr())

	s, body := r.call(http.MethodPost, "/api/daemon/heartbeat", `{"runtime_id":"r1"}`, http.Header{"Authorization": {"Bearer pod-ticket"}})
	if s != http.StatusOK || body != `leader: {"runtime_id":"r1"}` {
		t.Fatalf("the forwarded call = %d %q, want the leader's answer", s, body)
	}
	seen := leader.requests()
	if len(seen) != 1 {
		t.Fatalf("the leader saw %d requests, want 1", len(seen))
	}
	if got := seen[0]; got.URL.Path != "/api/daemon/heartbeat" || got.Header.Get("Authorization") != "Bearer pod-ticket" || got.Header.Get("Sandbox-Manager-Forwarded") == "" {
		t.Fatalf("the leader saw %s %v, want the pod's call with its ticket, marked forwarded", got.URL.Path, got.Header)
	}

	conn, err := net.Dial("tcp", strings.TrimPrefix(r.server.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = io.WriteString(conn, "GET /api/daemon/ws HTTP/1.1\r\nHost: manager\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("the wake socket through the follower = %v, %v; want 101", resp, err)
	}
	_, _ = io.WriteString(conn, "wake")
	echo := make([]byte, 4)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(br, echo); err != nil || string(echo) != "wake" {
		t.Fatalf("the wake socket echoed %q, %v; want wake", echo, err)
	}

	conn.Close()
	eventually(t, "both forwards counted", func() bool { _, b := r.readiness(); return b["forwarded"] == float64(2) })
	if got := r.elector.seen(); len(got) != 0 {
		t.Fatalf("a follower did %v", got)
	}
}

// A request is forwarded once at most: a follower answers one already
// forwarded with 503, marked so that the follower that forwarded it tries
// again; and it never forwards to its own address (an admin listener on
// loopback, the same in every replica).
func TestForwardingNeverLoops(t *testing.T) {
	leader := newFakeLeader(t)
	r := following(t, leader.addr())
	req, _ := http.NewRequest(http.MethodPost, r.server.URL+"/api/daemon/heartbeat", strings.NewReader("{}"))
	req.Header.Set("Sandbox-Manager-Forwarded", "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Sandbox-Manager-Not-Leader") == "" {
		t.Fatalf("a forwarded request at a follower = %d %v, want 503 marked not leader", resp.StatusCode, resp.Header)
	}
	if n := len(leader.requests()); n != 0 {
		t.Fatalf("the forwarded request was forwarded again: the leader saw %d", n)
	}

	r.elector.setLeader("replica-a", map[string]string{manager.ListenerPods: "127.0.0.1:1"})
	eventually(t, "the follower to read the new address", func() bool {
		s, _ := r.call(http.MethodGet, "/v1/inventory", "", nil)
		return s == http.StatusServiceUnavailable
	})
	before := len(leader.requests())
	s, body := r.call(http.MethodGet, "/v1/inventory", "", nil)
	if s != http.StatusServiceUnavailable || !strings.Contains(body, "replica-a") {
		t.Fatalf("with the leader at the follower's own address: %d %q, want 503 naming the leader", s, body)
	}
	if n := len(leader.requests()); n != before {
		t.Fatalf("the leader saw %d more requests, want none", n-before)
	}
}

// While the leader cannot be reached (it died, its leadership not expired
// yet), a pod's call waits; the follower that then takes over serves it
// itself, its body intact.
func TestAFollowerThatTakesOverServesTheCallsThatWaited(t *testing.T) {
	dead, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gone := dead.Addr().String()
	dead.Close()
	r := following(t, gone)
	served := make(chan string, 1)
	go func() {
		s, b := r.call(http.MethodPost, "/api/daemon/tasks/t1/complete", "done", nil)
		if s != http.StatusOK {
			b = http.StatusText(s) + ": " + b
		}
		served <- b
	}()
	select {
	case b := <-served:
		t.Fatalf("the call was answered %q while the leader could not be reached, want it to wait", b)
	case <-time.After(testTTL / 2):
	}
	close(r.takeOver)
	r.elector.setFree()
	if b := <-served; b != "served: done" {
		t.Fatalf("the call that waited = %q, want served here: done", b)
	}
}

// A forward that reaches a replica that no longer leads (it steps down) is
// sent again, body and all, to the replica that leads next.
func TestAForwardToAReplicaThatStepsDownGoesToTheNextLeader(t *testing.T) {
	old, next := newFakeLeader(t), newFakeLeader(t)
	old.setNotLeader(true)
	r := following(t, old.addr())
	served := make(chan string, 1)
	go func() {
		_, b := r.call(http.MethodPost, "/api/daemon/register", "pod-7", nil)
		served <- b
	}()
	eventually(t, "the stepping-down replica to be asked", func() bool { return len(old.requests()) > 0 })
	r.elector.setLeader("replica-b", map[string]string{manager.ListenerPods: next.addr()})
	if b := <-served; b != "leader: pod-7" {
		t.Fatalf("the call = %q, want the next leader's answer to it", b)
	}
}

// A follower that cannot read the leadership is not Ready; nor does a call
// wait forever when no replica leads: it is refused after twice the TTL.
func TestAFollowerWithoutTheDatabaseIsNotReady(t *testing.T) {
	r := newLeaderRig(t, nil)
	eventually(t, "the follower to be Ready", func() bool { s, _ := r.readiness(); return s == http.StatusOK })
	start := time.Now()
	if s, _ := r.call(http.MethodPost, "/api/daemon/register", "{}", nil); s != http.StatusServiceUnavailable {
		t.Fatalf("a call while nobody leads = %d, want 503 at last", s)
	}
	if took := time.Since(start); took < 2*testTTL {
		t.Fatalf("the call was refused after %s, want it to wait %s", took, 2*testTTL)
	}
	r.elector.setReadErr(errors.New("connection refused"))
	eventually(t, "the follower to be unready", func() bool { s, _ := r.readiness(); return s == http.StatusServiceUnavailable })
	r.elector.setReadErr(nil)
	eventually(t, "the follower to be Ready again", func() bool { s, _ := r.readiness(); return s == http.StatusOK })
}

// The leader records where it is reached as it acquires the leadership.
func TestTheLeaderRecordsItsAddresses(t *testing.T) {
	addrs := map[string]string{manager.ListenerPods: "10.0.0.5:8790", manager.ListenerAdmin: "127.0.0.1:8791"}
	r := newLeaderRig(t, addrs)
	r.leading()
	r.elector.mu.Lock()
	defer r.elector.mu.Unlock()
	if got := r.elector.recorded; len(got) != 2 || got[manager.ListenerPods] != "10.0.0.5:8790" || got[manager.ListenerAdmin] != "127.0.0.1:8791" {
		t.Fatalf("recorded %v, want %v", got, addrs)
	}
}

// drain has the stopped replica serve what it is still sent, as it does
// until its listeners close, for the rest of the test.
func (r *leaderRig) drain() {
	ctx, cancel := context.WithCancel(context.Background())
	r.t.Cleanup(cancel)
	go r.replica.Drain(ctx)
}

// A stopped leader is not Ready at once, so the Service stops sending it
// connections, but what it is still sent until then is served: a call that
// comes while it steps down waits, and is forwarded to the next leader once
// that one leads, as is a call that comes after it stepped down. A pod's
// agent does not send its comment again.
func TestAStoppedLeaderForwardsWhatItIsStillSentToTheNextLeader(t *testing.T) {
	next := newFakeLeader(t)
	r := newLeaderRig(t, map[string]string{manager.ListenerPods: "127.0.0.1:1"})
	r.leading()
	r.flushing = make(chan struct{})
	r.stop()
	eventually(t, "the leader to step down", func() bool { return slices.Contains(r.elector.seen(), "flush") })
	if s, b := r.readiness(); s != http.StatusServiceUnavailable {
		t.Fatalf("/readyz = %d %v while stepping down, want 503", s, b)
	}
	served := make(chan string, 1)
	go func() {
		s, b := r.call(http.MethodPost, "/api/issues/i1/comments", "the agent's comment", nil)
		served <- fmt.Sprintf("%d %s", s, b)
	}()
	select {
	case b := <-served:
		t.Fatalf("a call while the leader steps down was answered %q, want it to wait", b)
	case <-time.After(testTTL / 2):
	}
	close(r.flushing)
	if err := r.lead(); err != nil {
		t.Fatalf("Lead = %v", err)
	}
	r.drain()
	r.elector.setLeader("replica-b", map[string]string{manager.ListenerPods: next.addr()})
	if b := <-served; b != "200 leader: the agent's comment" {
		t.Fatalf("the call sent while stepping down = %q, want the next leader's answer", b)
	}
	if s, b := r.call(http.MethodPost, "/api/daemon/heartbeat", "after", nil); s != http.StatusOK || b != "leader: after" {
		t.Fatalf("a call after stepping down = %d %q, want the next leader's answer", s, b)
	}
	if s, b := r.readiness(); s != http.StatusServiceUnavailable || b["status"] != "stopping" {
		t.Fatalf("/readyz = %d %v once stopped, want 503 stopping", s, b)
	}
}

// A stopped follower is not Ready, and forwards what it is still sent to
// the leader; it never takes over, and answers a forwarded request as a
// replica that does not lead.
func TestAStoppedFollowerForwardsWhatItIsStillSent(t *testing.T) {
	leader := newFakeLeader(t)
	r := following(t, leader.addr())
	r.stop()
	if err := r.lead(); err != nil {
		t.Fatalf("Lead = %v", err)
	}
	r.drain()
	if s, b := r.readiness(); s != http.StatusServiceUnavailable || b["status"] != "stopping" {
		t.Fatalf("/readyz = %d %v once stopped, want 503 stopping", s, b)
	}
	if s, b := r.call(http.MethodPost, "/api/daemon/heartbeat", "pod-7", nil); s != http.StatusOK || b != "leader: pod-7" {
		t.Fatalf("a call to the stopped follower = %d %q, want the leader's answer", s, b)
	}
	resp, err := http.DefaultClient.Do(func() *http.Request {
		req, _ := http.NewRequest(http.MethodPost, r.server.URL+"/api/daemon/heartbeat", strings.NewReader("{}"))
		req.Header.Set("Sandbox-Manager-Forwarded", "1")
		return req
	}())
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Sandbox-Manager-Not-Leader") == "" {
		t.Fatalf("a forwarded request at a stopped follower = %d %v, want 503 marked not leader", resp.StatusCode, resp.Header)
	}
	r.elector.setFree()
	time.Sleep(testTTL / 2)
	if got := r.elector.seen(); len(got) != 0 {
		t.Fatalf("a stopped follower did %v", got)
	}
}
