package core_test

import (
	"slices"
	"testing"
	"time"

	"sandbox-manager/internal/core"
	"sandbox-manager/internal/policy"
)

// B's guarantee of 1 is all lent: while B has nothing to run, A runs on
// both pods of the budget. Once B's task arrives, A takes no more, and B
// gets the room A's task leaves when it ends. A's running task is never
// stopped.
func TestAnIdleLendersPodServesAnotherAndComesBackWhenItsTaskEnds(t *testing.T) {
	r := newRig(t, core.Config{HoldTimeout: time.Hour, MaxPods: 2},
		tenant("A", policy.TenantSettings{}), tenant("B", policy.TenantSettings{Guarantee: 1, LendingLimit: 1}))
	r.pool.add("p1", "A", "B")
	r.pool.add("p2", "A", "B")
	r.source.addTask("A", policy.KindPool, "a1", "issue:1", "alice", 2*time.Second)
	r.source.addTask("A", policy.KindPool, "a2", "issue:2", "alice", time.Second)
	r.dispatch()
	r.dispatch()
	if claims, _, _ := r.source.snapshot(); !slices.Equal(claims, []string{"A", "A"}) {
		t.Fatalf("claims %v: B wants nothing, so A borrows its guarantee", claims)
	}
	for _, pod := range []string{"p1", "p2"} {
		if got := r.next(pod); got == "" {
			t.Fatalf("%s picked up nothing", pod)
		}
	}

	r.source.addTask("A", policy.KindPool, "a3", "issue:3", "alice", time.Hour)
	r.source.addTask("B", policy.KindPool, "b1", "issue:4", "bob", 0)
	r.dispatch()
	if claims, _, _ := r.source.snapshot(); len(claims) != 2 {
		t.Fatalf("claims %v: the budget is full of running tasks, and A may not take B's room", claims)
	}

	r.core.TaskEnded("p1", "a1", "pod reported complete")
	r.pool.add("p3", "A", "B")
	r.dispatch()
	if claims, _, _ := r.source.snapshot(); !slices.Equal(claims, []string{"A", "A", "B"}) {
		t.Fatalf("claims %v: A's task ended, so B gets its room back before A's older task", claims)
	}
	if got := r.next("p3"); got != "b1" {
		t.Fatalf("p3 picked up %q, want B's b1", got)
	}
}
