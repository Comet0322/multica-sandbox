package manager_test

// A hold is a paused sandbox of the sandbox service: the key's next task
// resumes it, the same sandbox and pod token in the next generation, and no
// pod runs in between.

import (
	"slices"
	"testing"
	"time"

	"sandbox-manager/internal/sandbox/sandboxtest"
)

// pausedHold runs t1 of issue-1 on a pod and ends it, so that its sandbox is
// held and paused, with a second pod warm beside it: the claim for the key's
// next task is made against a warm pod, which the held sandbox then takes
// the task from.
func pausedHold(t *testing.T) (w *serviceWorld, h *harness, held, warm *simPod) {
	t.Helper()
	w = newServiceWorld(t)
	h = w.manager(1, 4, holding(time.Hour))
	held = h.newPod("pool-0")
	held.start()
	w.upstream.enqueueIssue("t1", "issue-1")
	held.claimUntil("t1")
	if code := held.report("t1", "start"); code != 200 {
		t.Fatalf("t1's start: %d", code)
	}
	if code := held.report("t1", "complete"); code != 200 {
		t.Fatalf("t1's completion: %d", code)
	}
	eventually(t, "the held sandbox paused", func() bool {
		sb, _ := w.svc.Get(held.id)
		return sb.State == sandboxtest.Paused
	})
	if inv := h.inventory(); inv.Held != 1 {
		t.Fatalf("a pod whose keyed task ended should be held: %+v", inv)
	}
	warm = h.newPod("pool-1")
	warm.start()
	return w, h, held, warm
}

func TestTheSecondTaskOfAnIssueResumesItsPausedSandbox(t *testing.T) {
	t.Parallel()
	w, h, held, warm := pausedHold(t)

	// No pod runs between the two tasks: the sandbox stays paused, at its
	// first generation, however many ticks pass.
	for range 3 {
		h.dispatch()
	}
	if sb, _ := w.svc.Get(held.id); sb.State != sandboxtest.Paused || sb.Generation != 1 {
		t.Fatalf("the held sandbox is %s at generation %d between the tasks, want paused at 1", sb.State, sb.Generation)
	}

	w.upstream.enqueueIssue("t2", "issue-1")
	// The same simulated daemon, with the same pod token, is handed it once
	// the service lists the sandbox running at the next generation.
	held.claimUntil("t2")
	if sb, _ := w.svc.Get(held.id); sb.State != sandboxtest.Running || sb.Generation != 2 {
		t.Fatalf("the held sandbox is %s at generation %d, want running at 2", sb.State, sb.Generation)
	}
	if got := warm.pollBatch(); len(got) != 0 {
		t.Fatalf("the warm pod was handed %v, want the resumed pod to take t2", got)
	}

	// The pause came before the resume, and the sandbox was never deleted.
	// (The resume may be asked twice, by the call and by a poll that listed
	// the sandbox paused meanwhile; the service answers the second at once.)
	calls := w.svc.Calls()
	pause, resume := slices.Index(calls, "POST /pause "+held.id), slices.Index(calls, "POST /resume "+held.id)
	if pause < 0 || resume < pause {
		t.Fatalf("calls %q, want the pause of %s, then its resume", calls, held.id)
	}
	if slices.Contains(calls, "DELETE / "+held.id) {
		t.Fatalf("calls %q: the held sandbox was deleted", calls)
	}
	if _, failed := w.upstream.failureOf("t2"); failed {
		t.Fatal("t2 failed")
	}
}

func TestAFailedResumeRunsTheTaskOnceOnAFreshSandbox(t *testing.T) {
	t.Parallel()
	w, h, held, warm := pausedHold(t)

	// Every resume fails, not just the next: the poll may ask the service to
	// resume again before it has listed the first failure, and a second ask
	// that succeeded would run t2 on the held sandbox after all.
	w.svc.FailNextResume("*")
	w.upstream.enqueueIssue("t2", "issue-1")
	// The service gives up the resume: the sandbox is reported lost and
	// deleted, and t2, which had not started, takes the warm sandbox.
	if got := warm.claimUntil("t2"); !slices.Equal(got, []string{"t2"}) {
		t.Fatalf("the warm pod was handed %v, want t2", got)
	}
	if code := warm.report("t2", "start"); code != 200 {
		t.Fatalf("t2's start on the fresh pod: %d", code)
	}
	eventually(t, "the held sandbox deleted", func() bool { return !w.svc.Has(held.id) })
	h.dispatch()
	if got := warm.pollBatch(); len(got) != 0 {
		t.Fatalf("t2 was handed again: %v", got)
	}
	for _, id := range []string{"t1", "t2"} {
		if why, failed := w.upstream.failureOf(id); failed {
			t.Fatalf("%s failed upstream: %s", id, why)
		}
	}
	if n := w.upstream.callCount("POST /api/daemon/tasks/claim"); n < 1 {
		t.Fatalf("claims = %d", n)
	}
}
