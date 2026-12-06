package store_test

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"sandbox-manager/internal/core"
	"sandbox-manager/internal/policy"
	"sandbox-manager/internal/store"
)

// replica opens the store as the named replica, not leading.
func replica(t *testing.T, u, name string) *store.Store {
	t.Helper()
	s, err := store.Open(t.Context(), store.Config{Replica: name, URL: u, PayloadKey: key})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func acquire(t *testing.T, s *store.Store, ttl time.Duration) (int64, bool) {
	t.Helper()
	term, ok, err := s.Acquire(t.Context(), ttl, nil)
	if err != nil {
		t.Fatal(err)
	}
	return term, ok
}

// awaitAcquire tries to acquire every 50 ms until it does.
func awaitAcquire(t *testing.T, s *store.Store, ttl time.Duration) int64 {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if term, ok := acquire(t, s, ttl); ok {
			return term
		}
		if time.Now().After(deadline) {
			t.Fatal("never acquired the leadership")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func goneRow(id string) core.PodRow {
	return core.PodRow{ID: id, Phase: policy.PhaseIdle, ReadyAt: at(0), GoneAt: at(1)}
}

// Of two replicas one leads; the other leads once the first releases, in a
// later term.
func TestOneReplicaLeadsUntilItReleases(t *testing.T) {
	u, _ := newSchema(t)
	a, b := replica(t, u, "replica-a"), replica(t, u, "replica-b")
	first, ok := acquire(t, a, time.Minute)
	if !ok {
		t.Fatal("the first replica did not get the free leadership")
	}
	if _, ok := acquire(t, b, time.Minute); ok {
		t.Fatal("a second replica took a leadership another holds")
	}
	if err := a.Release(t.Context()); err != nil {
		t.Fatal(err)
	}
	second, ok := acquire(t, b, time.Minute)
	if !ok || second <= first {
		t.Fatalf("after the release: Acquire = %d, %v; want a term after %d", second, ok, first)
	}
	if err := a.Write(t.Context(), []core.PodRow{goneRow("pod-a")}, nil); !errors.Is(err, core.ErrDeposed) {
		t.Fatalf("a replica that released wrote: %v", err)
	}
}

// A leader that renews keeps its term past its TTL; one that stops renewing
// loses the leadership to another replica once the TTL passes, and from then
// on its renewal fails and its writes write nothing.
func TestRenewalKeepsTheLeadershipAndItsLossFencesWrites(t *testing.T) {
	u, conn := newSchema(t)
	a, b := replica(t, u, "replica-a"), replica(t, u, "replica-b")
	ttl := time.Second
	term, _ := acquire(t, a, ttl)
	for range 4 {
		time.Sleep(ttl / 2)
		if ok, err := a.Renew(t.Context(), ttl); err != nil || !ok {
			t.Fatalf("Renew = %v, %v; want the leadership kept", ok, err)
		}
		if _, ok := acquire(t, b, ttl); ok {
			t.Fatal("another replica took a leadership that was renewed")
		}
	}
	if got := column[int64](t, conn, `SELECT generation FROM leader`); got != term {
		t.Fatalf("renewals changed the term to %d, want %d", got, term)
	}
	write(t, a, []core.PodRow{goneRow("pod-a")}, nil)

	later := awaitAcquire(t, b, time.Minute)
	if later <= term {
		t.Fatalf("the new leader's term %d is not after %d", later, term)
	}
	err := a.Write(t.Context(), []core.PodRow{goneRow("pod-deposed")}, nil)
	if !errors.Is(err, core.ErrDeposed) {
		t.Fatalf("the deposed leader's write = %v, want ErrDeposed", err)
	}
	if ok, err := a.Renew(t.Context(), ttl); err != nil || ok {
		t.Fatalf("the deposed leader's Renew = %v, %v; want false", ok, err)
	}
	write(t, b, []core.PodRow{goneRow("pod-b")}, nil)
	if got := ids(t, conn, `SELECT id FROM pods ORDER BY id`); !reflect.DeepEqual(got, []string{"pod-a", "pod-b"}) {
		t.Fatalf("pods = %v, want the first leader's and the second's, not the deposed one's", got)
	}
	if err := a.Release(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, ok := acquire(t, a, ttl); ok {
		t.Fatal("the deposed leader's release freed the new leader's leadership")
	}
}

// Every other replica reads who leads and where it is reached, as the leader
// recorded when it acquired; nobody once the leadership is released or
// expired, and a replica never reads itself.
func TestTheLeadersAddressesAreReadByTheOthers(t *testing.T) {
	u, _ := newSchema(t)
	a, b := replica(t, u, "replica-a"), replica(t, u, "replica-b")
	leader := func(s *store.Store) (string, map[string]string) {
		t.Helper()
		name, addrs, err := s.Leader(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return name, addrs
	}
	if name, _ := leader(b); name != "" {
		t.Fatalf("before any acquisition the leader is %q, want none", name)
	}
	addrs := map[string]string{"pods": "10.0.0.5:8790", "admin": "127.0.0.1:8791"}
	if _, ok, err := a.Acquire(t.Context(), time.Minute, addrs); err != nil || !ok {
		t.Fatalf("Acquire = %v, %v", ok, err)
	}
	if name, got := leader(b); name != "replica-a" || !reflect.DeepEqual(got, addrs) {
		t.Fatalf("the follower reads %q at %v, want replica-a at %v", name, got, addrs)
	}
	if name, _ := leader(a); name != "" {
		t.Fatalf("the leader reads %q as the leader, want none: never itself", name)
	}
	if err := a.Release(t.Context()); err != nil {
		t.Fatal(err)
	}
	if name, _ := leader(b); name != "" {
		t.Fatalf("after the release the leader is %q, want none", name)
	}
	moved := map[string]string{"pods": "10.0.0.6:8790"}
	if _, ok, err := b.Acquire(t.Context(), 500*time.Millisecond, moved); err != nil || !ok {
		t.Fatalf("Acquire = %v, %v", ok, err)
	}
	if name, got := leader(a); name != "replica-b" || !reflect.DeepEqual(got, moved) {
		t.Fatalf("after the takeover %q at %v, want replica-b at %v", name, got, moved)
	}
	time.Sleep(time.Second)
	if name, _ := leader(a); name != "" {
		t.Fatalf("after the TTL the leader is %q, want none", name)
	}
}

// A replica that comes back under the name of one that died takes the
// leadership over at once, in a new term that fences the dead one out.
func TestAReplicaBackUnderItsNameTakesOverAtOnce(t *testing.T) {
	u, _ := newSchema(t)
	dead := replica(t, u, "replica-a")
	term, _ := acquire(t, dead, time.Hour)
	back := replica(t, u, "replica-a")
	again, ok := acquire(t, back, time.Hour)
	if !ok || again <= term {
		t.Fatalf("Acquire = %d, %v; want a term after %d at once", again, ok, term)
	}
	if err := dead.Write(t.Context(), []core.PodRow{goneRow("pod-dead")}, nil); !errors.Is(err, core.ErrDeposed) {
		t.Fatalf("the earlier process's write = %v, want ErrDeposed", err)
	}
	write(t, back, []core.PodRow{goneRow("pod-back")}, nil)
}

// The fence holds across the commit: an acquisition waits for a write in
// flight, and a write that waited for an acquisition writes nothing.
func TestTheFenceHoldsAcrossTheCommit(t *testing.T) {
	u, conn := newSchema(t)
	a, b := replica(t, u, "replica-a"), replica(t, u, "replica-b")
	acquire(t, a, 300*time.Millisecond)

	t.Run("an acquisition waits for a write in flight", func(t *testing.T) {
		tx, err := conn.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		// What a's write holds while it is in flight.
		if _, err := tx.Exec(t.Context(), `SELECT FROM leader WHERE holder = 'replica-a' FOR SHARE`); err != nil {
			t.Fatal(err)
		}
		time.Sleep(400 * time.Millisecond) // a's lease has expired meanwhile
		got := make(chan bool, 1)
		go func() {
			_, ok, err := b.Acquire(t.Context(), time.Minute, nil)
			got <- ok && err == nil
		}()
		select {
		case <-got:
			t.Fatal("the acquisition went through while a write held the leader row")
		case <-time.After(300 * time.Millisecond):
		}
		if err := tx.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}
		if !<-got {
			t.Fatal("the acquisition failed once the write committed")
		}
	})

	t.Run("a write that waited for an acquisition writes nothing", func(t *testing.T) {
		tx, err := conn.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		// An acquisition by a third replica, not yet committed.
		if _, err := tx.Exec(t.Context(), `UPDATE leader SET holder = 'replica-c', generation = generation + 1`); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- b.Write(t.Context(), []core.PodRow{goneRow("pod-late")}, nil) }()
		select {
		case err := <-done:
			t.Fatalf("the write did not wait for the acquisition: %v", err)
		case <-time.After(300 * time.Millisecond):
		}
		if err := tx.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := <-done; !errors.Is(err, core.ErrDeposed) {
			t.Fatalf("the write = %v, want ErrDeposed", err)
		}
		if n := column[int64](t, conn, `SELECT count(*) FROM pods`); n != 0 {
			t.Fatalf("%d pods written, want none", n)
		}
	})
}

// A deposed store prunes nothing.
func TestADeposedStorePrunesNothing(t *testing.T) {
	u, conn := newSchema(t)
	a, b := replica(t, u, "replica-a"), replica(t, u, "replica-b")
	acquire(t, a, 200*time.Millisecond)
	awaitAcquire(t, b, time.Minute)
	write(t, b, []core.PodRow{goneRow("pod-old")}, nil)
	if p, n, err := a.Prune(t.Context(), at(60)); p+n != 0 || err != nil {
		t.Fatalf("the deposed store's Prune = %d, %d, %v; want nothing deleted", p, n, err)
	}
	if n := column[int64](t, conn, `SELECT count(*) FROM pods`); n != 1 {
		t.Fatalf("%d pods left, want 1", n)
	}
	if p, _, err := b.Prune(t.Context(), at(60)); p != 1 || err != nil {
		t.Fatalf("the leader's Prune = %d, %v; want the pod deleted", p, err)
	}
}
