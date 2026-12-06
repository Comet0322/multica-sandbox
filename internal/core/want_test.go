package core_test

import (
	"testing"

	"sandbox-manager/internal/core"
	"sandbox-manager/internal/policy"
)

// Each dispatch tick tells the pool how many pods the queued tasks could
// take, so a burst gets its pods at once rather than one per tick.
func TestTheDispatchTellsThePoolWhatTheQueueWants(t *testing.T) {
	r := newRig(t, core.Config{}, tenant("A", policy.TenantSettings{}))
	for _, id := range []string{"t1", "t2", "t3"} {
		r.source.addTask("A", policy.KindPool, id, "", "alice", 0)
	}
	r.dispatch()
	r.pool.mu.Lock()
	wanted := r.pool.wanted
	r.pool.mu.Unlock()
	if wanted != 3 {
		t.Fatalf("wanted %d, want 3: three tasks queued and no pod", wanted)
	}
}
