package core

import (
	"sync"
	"time"
)

// Timing is how often a call was made and how long it took, since the core
// started: totals only grow, so a reader that samples them takes the
// difference of two samples.
type Timing struct {
	Count        int64   `json:"count"`
	SecondsTotal float64 `json:"seconds_total"`
	SecondsMax   float64 `json:"seconds_max"`
}

// Timings are the core's own costs: the dispatch tick, the pending-list
// reads and claims it makes upstream, and the writes of the dispatch record.
type Timings struct {
	DispatchTick Timing `json:"dispatch_tick"`
	PendingRead  Timing `json:"pending_read"`
	Claim        Timing `json:"claim"`
	RecordWrite  Timing `json:"record_write"`
}

type timer struct {
	mu sync.Mutex
	t  Timing
}

// since adds the time since start.
func (tm *timer) since(start time.Time) {
	s := time.Since(start).Seconds()
	tm.mu.Lock()
	defer tm.mu.Unlock()
	tm.t.Count++
	tm.t.SecondsTotal += s
	tm.t.SecondsMax = max(tm.t.SecondsMax, s)
}

func (tm *timer) get() Timing {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	return tm.t
}

// Timings reports the core's costs so far.
func (c *Core) Timings() Timings {
	return Timings{DispatchTick: c.timeTick.get(), PendingRead: c.timePending.get(), Claim: c.timeClaim.get(),
		RecordWrite: c.timeWrite.get()}
}
