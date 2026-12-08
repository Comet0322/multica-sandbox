package core_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"sandbox-manager/internal/core"
	"sandbox-manager/internal/policy"
)

// state is the pool's state of a pod.
func (r *rig) state(pod string) core.PodState {
	info, ok := r.pool.Pod(pod)
	if !ok {
		return ""
	}
	return info.State
}

// runOn runs a task of key on the pod, from claim to end.
func (r *rig) runOn(pod, task, key string) {
	r.t.Helper()
	r.source.addTask("A", policy.KindPool, task, key, "alice", 0)
	r.dispatch()
	if got := r.next(pod); got != task {
		r.t.Fatalf("%s picked up %q, want %s", pod, got, task)
	}
	r.core.TaskEnded(pod, task, "pod reported complete")
}

// A pod whose task ended is paused for its key: it takes no room in the
// budget, so another key's task runs on a new pod beside it, and nothing is
// deleted.
func TestAHeldPodIsPausedAndTakesNoRoom(t *testing.T) {
	r := newRig(t, core.Config{HoldTimeout: time.Hour, MaxPods: 1}, tenant("A", policy.TenantSettings{}))
	r.pool.add("p1", "A")
	r.runOn("p1", "t1", "issue:1")
	if calls := r.pool.pauseCalls(); !slices.Equal(calls, []string{"pause p1"}) {
		t.Fatalf("pool calls %v, want p1 paused", calls)
	}
	if r.phase("p1") != policy.PhaseHeld || r.state("p1") != core.PodPaused {
		t.Fatalf("p1: %q, %q, want held and paused", r.phase("p1"), r.state("p1"))
	}

	r.pool.add("p2", "A")
	r.runOn("p2", "t2", "issue:2")
	if _, backs := r.pool.snapshot(); len(backs) != 0 {
		t.Fatalf("handed back %v, want nothing deleted for the budget", backs)
	}
	if r.phase("p1") != policy.PhaseHeld {
		t.Fatalf("p1: %q, want still held", r.phase("p1"))
	}
}

// The next task of the key resumes its held pod, which picks it up once it
// runs again.
func TestTheKeysNextTaskResumesItsPausedPod(t *testing.T) {
	r := newRig(t, core.Config{HoldTimeout: time.Hour}, tenant("A", policy.TenantSettings{}))
	r.pool.add("p1", "A")
	r.pool.add("p2", "A")
	r.runOn("p1", "t1", "issue:1")

	r.source.addTask("A", policy.KindPool, "t2", "issue:1", "alice", 0)
	r.dispatch()
	if calls := r.pool.pauseCalls(); !slices.Equal(calls, []string{"pause p1", "resume p1"}) {
		t.Fatalf("pool calls %v, want p1 paused then resumed", calls)
	}
	r.pool.resumed("p1")
	if got := r.next("p1"); got != "t2" {
		t.Fatalf("p1 picked up %q, want t2", got)
	}
	if r.phase("p2") != policy.PhaseWarm {
		t.Fatalf("p2: %q, want still warm", r.phase("p2"))
	}
}

// A pod the pool will not pause is handed back and forgotten: its key's next
// task starts on a fresh pod.
func TestAPodThatWillNotPauseIsHandedBack(t *testing.T) {
	r := newRig(t, core.Config{HoldTimeout: time.Hour}, tenant("A", policy.TenantSettings{}))
	r.pool.refuse = true
	r.pool.add("p1", "A")
	r.runOn("p1", "t1", "issue:1")
	_, backs := r.pool.snapshot()
	if len(backs) != 1 || !strings.HasPrefix(backs[0], "p1 it could not be paused") {
		t.Fatalf("handed back %v, want p1, not paused", backs)
	}
	if ph := r.phase("p1"); ph != "" {
		t.Fatalf("p1: %q, want forgotten", ph)
	}
}

// A paused pod lost while it resumes for a task (the service gave up, the
// snapshot is gone) leaves the task, which had not started, to a fresh pod:
// it runs once, and no failure is reported.
func TestAFailedResumeRunsTheTaskOnAFreshPod(t *testing.T) {
	r := newRig(t, core.Config{HoldTimeout: time.Hour}, tenant("A", policy.TenantSettings{}))
	r.pool.add("p1", "A")
	r.runOn("p1", "t1", "issue:1")

	r.pool.add("p2", "A")
	r.source.addTask("A", policy.KindPool, "t2", "issue:1", "alice", 0)
	r.dispatch()
	if r.state("p1") != core.PodResuming {
		t.Fatalf("p1: %q, want resuming", r.state("p1"))
	}
	r.pool.lose("p1")
	r.core.PodLost("p1", "the sandbox could not be resumed: the snapshot to restore is not available")
	r.dispatch()
	if got := r.next("p2"); got != "t2" {
		t.Fatalf("p2 picked up %q, want t2", got)
	}
	r.flush()
	if _, fails, _ := r.source.snapshot(); len(fails) != 0 {
		t.Fatalf("failure reports %v, want none: t2 never started", fails)
	}
}

// A restarted core keeps its held pod paused, and resumes it for the key's
// next task.
func TestARestartKeepsAPausedPodForItsKey(t *testing.T) {
	r := newRig(t, core.Config{HoldTimeout: time.Hour}, tenant("A", policy.TenantSettings{}))
	r.pool.add("p1", "A")
	r.runOn("p1", "t1", "issue:1")
	r.restart()
	if r.state("p1") != core.PodPaused || r.phase("p1") != policy.PhaseHeld {
		t.Fatalf("after the restart p1: %q, %q, want paused and held", r.state("p1"), r.phase("p1"))
	}
	r.pool.add("p2", "A")
	r.source.addTask("A", policy.KindPool, "t2", "issue:1", "alice", 0)
	r.dispatch()
	r.pool.resumed("p1")
	if got := r.next("p1"); got != "t2" {
		t.Fatalf("p1 picked up %q, want t2", got)
	}
}

// A resume the pool refuses for room (its count, with a create in flight,
// is ahead of the core's) is planned again with the budget full: the warm
// pod the claim was made against gives way, and the task runs on its key's
// pod once resumed.
func TestAResumeRefusedForRoomHasTheWarmPodGiveWay(t *testing.T) {
	r := newRig(t, core.Config{HoldTimeout: time.Hour, MaxPods: 2}, tenant("A", policy.TenantSettings{}))
	r.pool.add("p1", "A")
	r.pool.add("p2", "A")
	r.runOn("p1", "t1", "issue:1")

	r.pool.noRoom = 1
	r.source.addTask("A", policy.KindPool, "t2", "issue:1", "alice", 0)
	r.dispatch()
	if calls := r.pool.pauseCalls(); !slices.Equal(calls, []string{"pause p1", "resume p1", "resume p1"}) {
		t.Fatalf("pool calls %v, want p1 paused, its resume refused, then resumed", calls)
	}
	if _, backs := r.pool.snapshot(); len(backs) != 1 || !strings.HasPrefix(backs[0], "p2 a paused pod resumes in its place") {
		t.Fatalf("handed back %v, want p2 given way", backs)
	}
	r.pool.resumed("p1")
	if got := r.next("p1"); got != "t2" {
		t.Fatalf("p1 picked up %q, want t2", got)
	}
}

// The pool gets the pauses and resumes in the order the policy decided them,
// whichever goroutine carries each out: a resume decided after a pause never
// reaches the pool first, which would leave the pod paused with a task on it.
func TestAPauseAndTheResumeAfterItReachThePoolInOrder(t *testing.T) {
	r := newRig(t, core.Config{HoldTimeout: time.Hour}, tenant("A", policy.TenantSettings{}))
	r.pool.add("p1", "A")
	r.pool.add("p2", "A")
	r.source.addTask("A", policy.KindPool, "t1", "issue:1", "alice", 0)
	r.dispatch()
	if got := r.next("p1"); got != "t1" {
		t.Fatalf("p1 picked up %q, want t1", got)
	}
	gate := make(chan struct{})
	r.pool.mu.Lock()
	r.pool.pauseGate = gate
	r.pool.mu.Unlock()
	ended := make(chan struct{})
	go func() {
		r.core.TaskEnded("p1", "t1", "pod reported complete")
		close(ended)
	}()
	// The task's end decided the pause; its call has not reached the pool.
	deadline := time.Now().Add(2 * time.Second)
	for r.phase("p1") != policy.PhaseHeld {
		if time.Now().After(deadline) {
			t.Fatal("p1 never held")
		}
		time.Sleep(time.Millisecond)
	}
	r.source.addTask("A", policy.KindPool, "t2", "issue:1", "alice", 0)
	r.dispatch()
	close(gate)
	<-ended
	if calls := r.pool.pauseCalls(); !slices.Equal(calls, []string{"pause p1", "resume p1"}) {
		t.Fatalf("pool calls %v, want p1 paused then resumed", calls)
	}
	if r.state("p1") != core.PodResuming {
		t.Fatalf("p1: %q, want resuming for t2", r.state("p1"))
	}
}

// With a linger, a pod whose task had a key keeps running for it: the key's
// next task runs on it with no pause or resume. Once the linger ends, the
// tick pauses it and it is held.
func TestALingeringPodRunsItsKeysNextTaskWithNoResume(t *testing.T) {
	r := newRig(t, core.Config{HoldTimeout: time.Hour, Linger: 5 * time.Minute}, tenant("A", policy.TenantSettings{}))
	r.pool.add("p1", "A")
	r.pool.add("p2", "A")
	r.runOn("p1", "t1", "issue:1")
	if calls := r.pool.pauseCalls(); len(calls) != 0 {
		t.Fatalf("pool calls %v, want p1 left running", calls)
	}
	if r.phase("p1") != policy.PhaseLinger || r.state("p1") == core.PodPaused {
		t.Fatalf("p1: %q, %q, want lingering and not paused", r.phase("p1"), r.state("p1"))
	}

	r.source.addTask("A", policy.KindPool, "t2", "issue:1", "alice", 0)
	r.dispatch()
	if got := r.next("p1"); got != "t2" {
		t.Fatalf("p1 picked up %q, want t2", got)
	}
	r.core.TaskEnded("p1", "t2", "pod reported complete")
	if calls := r.pool.pauseCalls(); len(calls) != 0 {
		t.Fatalf("pool calls %v, want no pause or resume", calls)
	}

	r.advance(5 * time.Minute)
	r.core.Touch()
	if calls := r.pool.pauseCalls(); !slices.Equal(calls, []string{"pause p1"}) {
		t.Fatalf("pool calls %v, want p1 paused once its linger ended", calls)
	}
	if r.phase("p1") != policy.PhaseHeld || r.state("p1") != core.PodPaused {
		t.Fatalf("p1: %q, %q, want held and paused", r.phase("p1"), r.state("p1"))
	}
}

// A restarted core keeps a lingering pod lingering, running, until its
// linger ends.
func TestALingeringPodLingersThroughARestart(t *testing.T) {
	r := newRig(t, core.Config{HoldTimeout: time.Hour, Linger: 5 * time.Minute}, tenant("A", policy.TenantSettings{}))
	r.pool.add("p1", "A")
	r.runOn("p1", "t1", "issue:1")
	r.restart()
	if r.phase("p1") != policy.PhaseLinger {
		t.Fatalf("p1 after the restart: %q, want lingering", r.phase("p1"))
	}
	// A claim is made against a warm or idle pod, as for a held key.
	r.pool.add("p2", "A")
	r.source.addTask("A", policy.KindPool, "t2", "issue:1", "alice", 0)
	r.dispatch()
	if got := r.next("p1"); got != "t2" {
		t.Fatalf("p1 picked up %q, want t2", got)
	}
	if calls := r.pool.pauseCalls(); len(calls) != 0 {
		t.Fatalf("pool calls %v, want no resume", calls)
	}
}
