package manager

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

// Several replicas of the manager may run; one leads. Only the leader talks
// to Multica, runs the pods and serves them and the administrators, so to
// Multica the replicas are still one daemon. The others wait to take over.
//
//	follower ──acquired──► taking over ──taken over──► leading
//	    │                       │                         │
//	    └──── stop ────────────►└──────► stepping down ◄──┘
//
// A replica steps down when it is stopped (it writes what it changed last
// and releases the leadership, so another takes over at once), when a
// renewal or a write finds another replica leading (deposed), or when it
// could not renew for RenewDeadline on its own clock: it then stops before
// the TTL lets anyone else in. After stepping down it exits; restarted, it
// is a follower.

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
	// DefaultRetryInterval is how often a follower tries to take over.
	DefaultRetryInterval = time.Second
)

// Elector is the leadership the replicas share: Postgres's in production
// (internal/store).
type Elector interface {
	// Acquire takes the leadership as a new term lasting ttl when no other
	// replica holds it; ok is false when one does.
	Acquire(ctx context.Context, ttl time.Duration) (term int64, ok bool, err error)
	// Renew extends the leadership to ttl from now; false when another
	// replica took it over.
	Renew(ctx context.Context, ttl time.Duration) (bool, error)
	// Release gives the leadership up at once.
	Release(ctx context.Context) error
}

// Leadership is how a replica leads. A zero duration means its default.
type Leadership struct {
	Elector                                          Elector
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

// Replica is one replica of the manager.
type Replica struct {
	l   Leadership
	log *slog.Logger

	mu sync.Mutex
	// idle is why the replica serves nothing, empty while it leads.
	idle string
	// takingOver is closed when a takeover under way ends, nil while none
	// is.
	takingOver chan struct{}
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
	return &Replica{l: l, log: log, idle: "a follower: another replica leads"}
}

const idleTakingOver = "taking over from the previous leader"

func (r *Replica) set(idle string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.idle = idle
	switch {
	case idle == idleTakingOver:
		r.takingOver = make(chan struct{})
	case r.takingOver != nil:
		close(r.takingOver)
		r.takingOver = nil
	}
}

// awaitTakeOver waits for a takeover under way to end, or ctx.
func (r *Replica) awaitTakeOver(ctx context.Context) {
	r.mu.Lock()
	ch := r.takingOver
	r.mu.Unlock()
	if ch == nil {
		return
	}
	select {
	case <-ch:
	case <-ctx.Done():
	}
}

// Idle is why the replica serves nothing, empty while it leads.
func (r *Replica) Idle() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.idle
}

// Gate serves h while the replica leads, and 503 with why otherwise; but
// /healthz always, since a follower is alive. A request that comes while the
// replica takes over waits for it, as it would in the listener's backlog of a
// manager starting, so a pod's daemon that calls at once is served rather
// than refused (a refused registration holds a daemon back for a minute);
// /readyz does not wait.
func (r *Replica) Gate(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/healthz" {
			if req.URL.Path != "/readyz" {
				r.awaitTakeOver(req.Context())
			}
			if why := r.Idle(); why != "" {
				http.Error(w, why, http.StatusServiceUnavailable)
				return
			}
		}
		h.ServeHTTP(w, req)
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
		return nil
	}
	work, stopWork := context.WithCancel(context.WithoutCancel(ctx))
	defer stopWork()
	lost := make(chan error, 1)
	go r.keep(work, since, lost)

	r.set(idleTakingOver)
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
		r.set("")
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
	r.set("stepping down")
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

// campaign tries to acquire the leadership every RetryInterval until it
// does, and returns its term and when the acquisition was sent; ok is false
// when ctx ended first.
func (r *Replica) campaign(ctx context.Context) (term int64, since time.Time, ok bool) {
	r.set("a follower: another replica leads")
	r.log.Info("a follower: waiting for the leadership")
	failing := false
	for {
		since = time.Now()
		actx, cancel := context.WithTimeout(ctx, r.l.RenewDeadline)
		term, ok, err := r.l.Elector.Acquire(actx, r.l.TTL)
		cancel()
		switch {
		case ok:
			r.log.Info("leadership acquired", "term", term)
			return term, since, true
		case err != nil && ctx.Err() == nil && !failing:
			r.log.Warn("acquire the leadership; trying again", "error", err)
		}
		failing = err != nil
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
