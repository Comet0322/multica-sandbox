package manager

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// Several replicas of the manager may run; one leads. Only the leader talks
// to Multica, runs the pods and serves them and the administrators, so to
// Multica the replicas are still one daemon. The others follow: each
// forwards what it is asked to the leader (forward.go), and waits to take
// over.
//
//	follower ──acquired──► taking over ──taken over──► leading
//	    │                       │                         │
//	    └──── stop ────────────►└──────► stepping down ◄──┘
//	    │                                      │
//	    └──────────────► stopped ◄─────────────┘
//
// A replica steps down when it is stopped (it writes what it changed last
// and releases the leadership, so another takes over at once), when a
// renewal or a write finds another replica leading (deposed), or when it
// could not renew for RenewDeadline on its own clock: it then stops before
// the TTL lets anyone else in. Stopped, it is no longer Ready, but serves
// what it is still sent, forwarding it to the next leader, while it drains
// (Drain); then it exits. Restarted, it is a follower.

// Leadership timings (client-go's leaseDuration, renewDeadline and
// retryPeriod split).
const (
	// DefaultLeaseTTL is how long a leadership lasts without a renewal.
	DefaultLeaseTTL = 15 * time.Second
	// DefaultRenewInterval is how often the leader renews.
	DefaultRenewInterval = 2 * time.Second
	// DefaultRenewDeadline is how long the leader goes on without a
	// renewal before it stops on its own; less than the TTL.
	DefaultRenewDeadline = 10 * time.Second
	// DefaultRetryInterval is how often a follower tries to take over, and
	// reads who leads.
	DefaultRetryInterval = time.Second
)

// Elector is the leadership the replicas share: Postgres's in production
// (internal/store).
type Elector interface {
	// Acquire takes the leadership as a new term lasting ttl when no other
	// replica holds it, and records where this replica is reached, by
	// listener; ok is false when another replica holds it.
	Acquire(ctx context.Context, ttl time.Duration, addresses map[string]string) (term int64, ok bool, err error)
	// Leader is the other replica that leads now and where it is reached,
	// by listener, as it recorded; an empty name when none does.
	Leader(ctx context.Context) (name string, addresses map[string]string, err error)
	// Renew extends the leadership to ttl from now; false when another
	// replica took it over.
	Renew(ctx context.Context, ttl time.Duration) (bool, error)
	// Release gives the leadership up at once.
	Release(ctx context.Context) error
}

// Leadership is how a replica leads. A zero duration means its default.
type Leadership struct {
	Elector Elector
	// Addresses are where the other replicas reach this one, by listener
	// (ListenerPods, ListenerAdmin): recorded when it acquires the
	// leadership, so that they forward to it.
	Addresses                                        map[string]string
	TTL, RenewInterval, RenewDeadline, RetryInterval time.Duration
}

// Term is what a replica does with the leadership.
type Term struct {
	// TakeOver takes over what the previous leader left. The replica
	// serves once it returns nil.
	TakeOver func(ctx context.Context) error
	// Run is the leader's work, until ctx ends.
	Run func(ctx context.Context)
	// Deposed is closed when a write found another replica leading.
	Deposed <-chan struct{}
	// Stop writes what the leader changed last, as it steps down of its
	// own accord, before it releases the leadership.
	Stop func(ctx context.Context) error
}

// ErrLeadershipLost is Lead's answer when the replica stopped leading
// because another replica leads, or may by now.
var ErrLeadershipLost = errors.New("the leadership was lost")

var errDeposed = fmt.Errorf("%w: another replica leads", ErrLeadershipLost)

// role is where a replica is in its leadership.
type role int

const (
	following role = iota
	takingOver
	leading
	steppingDown
	// stopped: it no longer leads nor tries to, and forwards to the leader
	// what it is sent while it drains.
	stopped
)

// peer is the replica that leads, as a follower last read it: an empty name
// when none does.
type peer struct {
	name      string
	addresses map[string]string
}

// replicaState is what a replica's requests are served by.
type replicaState struct {
	role role
	// leader is who leads while the replica follows.
	leader peer
	// reachable is whether the follower's last read of the leadership
	// reached the database.
	reachable bool
	// changed is closed when any of the above changes.
	changed <-chan struct{}
}

// Replica is one replica of the manager.
type Replica struct {
	l         Leadership
	log       *slog.Logger
	transport http.RoundTripper
	// forwarded counts the requests forwarded to the leader.
	forwarded atomic.Int64

	mu        sync.Mutex
	role      role
	leader    peer
	reachable bool
	changed   chan struct{}
	// failing holds the addresses forwards failed to reach since one last
	// did, so that each failure is logged once.
	failing map[string]bool
}

// NewReplica returns a follower.
func NewReplica(l Leadership, log *slog.Logger) *Replica {
	if log == nil {
		log = slog.Default()
	}
	for _, d := range []struct {
		v   *time.Duration
		def time.Duration
	}{{&l.TTL, DefaultLeaseTTL}, {&l.RenewInterval, DefaultRenewInterval}, {&l.RenewDeadline, DefaultRenewDeadline}, {&l.RetryInterval, DefaultRetryInterval}} {
		if *d.v <= 0 {
			*d.v = d.def
		}
	}
	return &Replica{l: l, log: log, transport: newForwardTransport(), changed: make(chan struct{}), failing: map[string]bool{}}
}

// state is the replica's state now.
func (r *Replica) state() replicaState {
	r.mu.Lock()
	defer r.mu.Unlock()
	return replicaState{role: r.role, leader: r.leader, reachable: r.reachable, changed: r.changed}
}

// update changes the state under the lock, and wakes the requests waiting
// for a change.
func (r *Replica) update(f func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f()
	close(r.changed)
	r.changed = make(chan struct{})
}

func (r *Replica) set(to role) { r.update(func() { r.role = to }) }

// observe records what the follower read of the leadership: whether it
// reached the database, and who leads.
func (r *Replica) observe(reachable bool, leader peer) {
	s := r.state()
	if s.reachable == reachable && s.leader.name == leader.name && maps.Equal(s.leader.addresses, leader.addresses) {
		return
	}
	if reachable && (s.leader.name != leader.name || !maps.Equal(s.leader.addresses, leader.addresses)) {
		if leader.name == "" {
			r.log.Info("a follower: no replica leads")
		} else {
			r.log.Info("a follower: forwarding to the leader", "leader", leader.name, "addresses", leader.addresses)
		}
	}
	r.update(func() {
		r.reachable = reachable
		if reachable {
			r.leader = leader
		}
	})
}

// Lead waits for the leadership, takes over, and leads until ctx ends or the
// leadership is lost. Stopped by ctx, it stops the work, writes what it
// changed last and releases the leadership, and returns nil; it returns an
// error wrapping ErrLeadershipLost when it lost the leadership, or why it
// could not take over. Call it once.
func (r *Replica) Lead(ctx context.Context, t Term) error {
	term, since, ok := r.campaign(ctx)
	if !ok {
		r.set(stopped)
		return nil
	}
	// Whoever led before this replica does not lead after it.
	defer r.update(func() { r.role, r.leader = stopped, peer{} })
	work, stopWork := context.WithCancel(context.WithoutCancel(ctx))
	defer stopWork()
	lost := make(chan error, 1)
	go r.keep(work, since, lost)

	r.set(takingOver)
	failed := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := t.TakeOver(work); err != nil {
			failed <- fmt.Errorf("take over from the previous leader: %w", err)
			return
		}
		if work.Err() != nil {
			return
		}
		r.set(leading)
		r.log.Info("leading: serving", "term", term)
		t.Run(work)
	}()

	var err error
	select {
	case <-ctx.Done():
	case err = <-failed:
	case err = <-lost:
	case <-t.Deposed:
		err = errDeposed
	}
	r.set(steppingDown)
	stopWork()
	select {
	case <-done:
	case <-time.After(r.l.RenewDeadline):
		r.log.Error("the leader's work did not stop in time")
	}
	if errors.Is(err, ErrLeadershipLost) {
		r.log.Error("stepped down", "term", term, "why", err.Error())
		if !errors.Is(err, errDeposed) {
			r.release(term)
		}
		return err
	}
	stop, cancel := context.WithTimeout(context.WithoutCancel(ctx), DefaultLeaseTTL)
	defer cancel()
	if serr := t.Stop(stop); serr != nil {
		r.log.Error("write the dispatch record before stepping down", "error", serr)
	}
	r.release(term)
	return err
}

// Drain serves what the replica is still sent after Lead returned, until
// ctx ends: it reads who leads every RetryInterval, and forwards each
// request to that leader, or holds it until one leads. The replica is not
// Ready meanwhile, so a Service stops sending it connections; call Drain
// while its listeners stay open for those it sends until then.
func (r *Replica) Drain(ctx context.Context) {
	for {
		rctx, cancel := context.WithTimeout(ctx, r.l.RenewDeadline)
		name, addresses, err := r.l.Elector.Leader(rctx)
		cancel()
		if ctx.Err() != nil {
			return
		}
		r.observe(err == nil, peer{name: name, addresses: addresses})
		select {
		case <-ctx.Done():
			return
		case <-time.After(r.l.RetryInterval):
		}
	}
}

// campaign tries to acquire the leadership every RetryInterval until it
// does, reading who leads meanwhile, and returns its term and when the
// acquisition was sent; ok is false when ctx ended first.
func (r *Replica) campaign(ctx context.Context) (term int64, since time.Time, ok bool) {
	r.log.Info("a follower: waiting for the leadership")
	failing := false
	for {
		since = time.Now()
		actx, cancel := context.WithTimeout(ctx, r.l.RenewDeadline)
		term, ok, err := r.l.Elector.Acquire(actx, r.l.TTL, r.l.Addresses)
		var leader peer
		if err == nil && !ok {
			leader.name, leader.addresses, err = r.l.Elector.Leader(actx)
		}
		cancel()
		switch {
		case ok:
			r.log.Info("leadership acquired", "term", term)
			return term, since, true
		case err != nil && ctx.Err() == nil && !failing:
			r.log.Warn("acquire the leadership; trying again", "error", err)
		}
		failing = err != nil
		if ctx.Err() == nil {
			r.observe(err == nil, leader)
		}
		select {
		case <-ctx.Done():
			return 0, time.Time{}, false
		case <-time.After(r.l.RetryInterval):
		}
	}
}

// keep renews the leadership every RenewInterval until ctx ends. It reports
// on lost when a renewal finds another replica leading, or when none
// succeeded for RenewDeadline since the last that did was sent: the TTL,
// counted by the database from a later moment, has not run out yet.
func (r *Replica) keep(ctx context.Context, since time.Time, lost chan<- error) {
	last := since
	tick := time.NewTicker(r.l.RenewInterval)
	defer tick.Stop()
	deadline := time.NewTimer(r.l.RenewDeadline - time.Since(last))
	defer deadline.Stop()
	failing := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-deadline.C:
			lost <- fmt.Errorf("%w: not renewed for %s", ErrLeadershipLost, time.Since(last).Round(time.Millisecond))
			return
		case <-tick.C:
		}
		rctx, cancel := context.WithDeadline(ctx, last.Add(r.l.RenewDeadline))
		sent := time.Now()
		ok, err := r.l.Elector.Renew(rctx, r.l.TTL)
		cancel()
		switch {
		case err == nil && ok:
			last = sent
			deadline.Reset(r.l.RenewDeadline - time.Since(last))
		case err == nil:
			lost <- errDeposed
			return
		case ctx.Err() == nil && !failing:
			r.log.Warn("renew the leadership; trying again", "error", err)
		}
		failing = err != nil
	}
}

// release gives the leadership up, if the replica still holds it.
func (r *Replica) release(term int64) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := r.l.Elector.Release(ctx); err != nil {
		r.log.Error("release the leadership", "term", term, "error", err)
		return
	}
	r.log.Info("leadership released", "term", term)
}
