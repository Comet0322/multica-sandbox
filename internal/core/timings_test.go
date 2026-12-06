package core_test

import (
	"testing"

	"sandbox-manager/internal/core"
	"sandbox-manager/internal/policy"
)

func TestTimingsCountTheTickAndItsCalls(t *testing.T) {
	r := newRig(t, core.Config{}, tenant("A", policy.TenantSettings{}))
	r.pool.add("p1", "A")
	r.source.add("A", "t1", "alice", 0)
	if got := r.core.Timings(); got != (core.Timings{}) {
		t.Fatalf("timings before any tick: %+v", got)
	}

	r.dispatch()
	r.dispatch()
	r.flush()

	got := r.core.Timings()
	if got.DispatchTick.Count != 2 || got.PendingRead.Count < 2 || got.Claim.Count < 1 || got.RecordWrite.Count < 1 {
		t.Fatalf("timings after two ticks that claimed t1: %+v", got)
	}
	if tk := got.DispatchTick; tk.SecondsTotal < tk.SecondsMax || tk.SecondsMax < 0 {
		t.Fatalf("the tick's total %v is below its longest %v", tk.SecondsTotal, tk.SecondsMax)
	}
}
