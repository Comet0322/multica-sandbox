package manager_test

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"sandbox-manager/internal/core"
	"sandbox-manager/internal/manager"
	"sandbox-manager/internal/sandbox/sandboxtest"
)

// The manager keeps its dispatch record in its store, so a manager that
// restarts carries on: the running task runs on and reports as before, the
// held pod takes its key's next task, and the idle pod is kept, running. The
// warm pod is not in the record and is deleted; a new one takes its place.
func TestARestartedManagerCarriesOnWithItsPods(t *testing.T) {
	w := newServiceWorld(t)
	hold := func(c *manager.Config) { c.HoldTimeout = 10 * time.Minute }
	h1 := w.manager(4, 4, hold)
	pods := h1.startedPods(4)

	w.upstream.enqueueIssue("t1", "issue-1")
	running := h1.runTask("t1", pods)
	if running.report("t1", "start") != http.StatusOK {
		t.Fatal("t1's start refused")
	}
	w.upstream.enqueueIssue("t2", "issue-2")
	held := h1.runTask("t2", pods)
	if held.report("t2", "start") != http.StatusOK || held.report("t2", "complete") != http.StatusOK {
		t.Fatal("t2's reports refused")
	}
	w.upstream.enqueueNoInitiator("t3")
	idle := h1.runTask("t3", pods)
	if idle.report("t3", "start") != http.StatusOK || idle.report("t3", "complete") != http.StatusOK {
		t.Fatal("t3's reports refused")
	}
	var warm *simPod
	for _, p := range pods {
		if p != running && p != held && p != idle {
			warm = p
		}
	}
	if st := w.store.task("t1").State; st != core.TaskRunning {
		t.Fatalf("t1 is %q in the record, want running", st)
	}
	h1.stop()

	// The held pod is a paused sandbox in the record, so it costs no pod;
	// the idle one runs. The new manager keeps one warm pod beside them, and
	// the budget has room for the held one to resume.
	h2 := w.manager(1, 5, hold)
	for _, p := range pods {
		p.h = h2
	}
	if h2.svc.Has(warm.id) {
		t.Fatalf("the warm pod %s, not in the record, was kept", warm.id)
	}
	if sb, _ := h2.svc.Get(held.id); sb.State != sandboxtest.Paused {
		t.Fatalf("the held pod is %s after the restart, want its sandbox kept paused", sb.State)
	}
	if sb, _ := h2.svc.Get(idle.id); sb.State != sandboxtest.Running {
		t.Fatalf("the idle pod is %s after the restart, want its sandbox kept running", sb.State)
	}
	pods = []*simPod{running, held, idle}
	// The running pod's daemon registered with the manager that stopped; its
	// next heartbeat makes it register again.
	if code := running.heartbeat(); code != http.StatusNotFound {
		t.Fatalf("heartbeat of a pod the restarted manager knows no registration of: %d, want 404", code)
	}
	for _, p := range []*simPod{running, held, idle} {
		p.startRaw()
	}
	if code := running.heartbeat(); code != http.StatusOK {
		t.Fatalf("heartbeat after registering again: %d", code)
	}
	if got := running.pollBatch(); len(got) != 0 {
		t.Fatalf("the running task's pod was handed %v", got)
	}
	if code := running.report("t1", "progress"); code != http.StatusOK {
		t.Fatalf("t1's progress report after the restart: %d", code)
	}
	if code := running.report("t1", "complete"); code != http.StatusOK {
		t.Fatalf("t1's completion after the restart: %d", code)
	}
	h2.wantEnded("t1", "pod reported complete")
	if _, failed := w.upstream.failureOf("t1"); failed {
		t.Fatal("the restart failed the running task")
	}
	if !slices.Contains(w.upstream.taskCallsSeen(), "t1 complete") {
		t.Fatalf("t1's completion was not relayed: %v", w.upstream.taskCallsSeen())
	}

	// The held pod takes its key's next task.
	w.upstream.enqueueIssue("t4", "issue-2")
	if got := h2.runTask("t4", pods); got != held {
		t.Fatalf("t4 of issue-2 went to %s, want the held pod %s", got.id, held.id)
	}
	// Another key takes the idle pod, not a warm one.
	w.upstream.enqueueIssue("t5", "issue-5")
	if got := h2.runTask("t5", pods); got != idle {
		t.Fatalf("t5 went to %s, want the idle pod %s", got.id, idle.id)
	}
	// The held pod resumed in the next generation, under its own ID.
	if sb, _ := h2.svc.Get(held.id); sb.State != sandboxtest.Running || sb.Generation != 2 {
		t.Fatalf("the held pod is %s at generation %d, want running at 2", sb.State, sb.Generation)
	}
	runs := 0
	for _, sb := range h2.svc.Sandboxes() {
		if sb.State != sandboxtest.Paused {
			runs++
		}
	}
	if runs > 5 {
		t.Fatalf("pods that run after the restart = %d, want at most the budget of 5", runs)
	}
}

// A task placed on a pod, or handed to it, that had not started when the
// manager stopped is handed to that pod again by the restarted manager, runs
// and is not failed.
func TestARestartedManagerHandsATaskNotStartedAgain(t *testing.T) {
	for _, handed := range []bool{false, true} {
		name := "placed"
		if handed {
			name = "handed"
		}
		t.Run(name, func(t *testing.T) {
			w := newServiceWorld(t)
			h1 := w.manager(1, 2)
			pods := h1.startedPods(1)
			w.upstream.enqueueIssue("t1", "issue-1")
			h1.dispatch()
			want := core.TaskPlaced
			if handed {
				want = core.TaskHanded
				if got := pods[0].pollBatch(); !slices.Equal(got, []string{"t1"}) {
					t.Fatalf("the pod got %v, want t1", got)
				}
			}
			if err := h1.pool.Flush(t.Context()); err != nil {
				t.Fatal(err)
			}
			if st := w.store.task("t1").State; st != want {
				t.Fatalf("t1 is %q in the record, want %q", st, want)
			}
			h1.stop()

			h2 := w.manager(1, 2)
			pods[0].h = h2
			// Until a pod registers the workspace again, the restarted
			// manager does not serve t1's runtime, and the daemon's first
			// call for t1 would be refused: t1 waits.
			if got := pods[0].pollBatch(); len(got) != 0 {
				t.Fatalf("before the pod registered again it got %v, want nothing", got)
			}
			if code := pods[0].heartbeat(); code != http.StatusNotFound {
				t.Fatalf("heartbeat after the restart: %d, want 404 so the daemon registers again", code)
			}
			if code, raw := pods[0].register(); code != http.StatusOK {
				t.Fatalf("register again: %d %s", code, raw)
			}
			if got := pods[0].pollBatch(); !slices.Equal(got, []string{"t1"}) {
				t.Fatalf("after the restart the pod got %v, want t1", got)
			}
			if code := pods[0].report("t1", "start"); code != http.StatusOK {
				t.Fatalf("t1's start after the restart: %d", code)
			}
			if got := pods[0].pollBatch(); len(got) != 0 {
				t.Fatalf("the pod got %v once t1 started, want nothing", got)
			}
			if code := pods[0].report("t1", "complete"); code != http.StatusOK {
				t.Fatalf("t1's completion after the restart: %d", code)
			}
			h2.wantEnded("t1", "pod reported complete")
			if why, failed := w.upstream.failureOf("t1"); failed {
				t.Fatalf("the restart failed t1: %s", why)
			}
		})
	}
}

// A restarted manager answers a pod's heartbeat with "runtime not found" until
// the pod registers again, and the stock daemon drops that runtime meanwhile
// and claims for the ones it still hosts. Handed a task of the dropped
// runtime, it would fail the task as offline. So a claim gets only a task of
// a runtime it names; the task is handed once the daemon claims for its
// runtime again, and runs.
func TestARestartedManagerHandsATaskOnlyForARuntimeTheDaemonClaimsFor(t *testing.T) {
	w := newServiceWorld(t)
	h1 := w.manager(1, 2)
	pods := h1.startedPods(1)
	w.upstream.enqueueIssue("t1", "issue-1")
	h1.dispatch()
	if err := h1.pool.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	h1.stop()

	h2 := w.manager(1, 2)
	pods[0].h = h2
	if code, raw := pods[0].register(); code != http.StatusOK {
		t.Fatalf("register again: %d %s", code, raw)
	}
	if got := pods[0].pollFor("runtime-b"); len(got) != 0 {
		t.Fatalf("a claim for runtime-b alone got %v, want nothing: t1 is runtime-a's", got)
	}
	if got := pods[0].pollFor("runtime-a", "runtime-b"); !slices.Equal(got, []string{"t1"}) {
		t.Fatalf("a claim for runtime-a got %v, want t1", got)
	}
	if code := pods[0].report("t1", "start"); code != http.StatusOK {
		t.Fatalf("t1's start: %d", code)
	}
	if code := pods[0].report("t1", "complete"); code != http.StatusOK {
		t.Fatalf("t1's completion: %d", code)
	}
	h2.wantEnded("t1", "pod reported complete")
	if why, failed := w.upstream.failureOf("t1"); failed {
		t.Fatalf("t1 failed: %s", why)
	}
}

// While the database cannot be written, no pod is handed a task, nothing
// more is claimed, and /readyz and the inventory say why; once it can, the
// manager carries on.
func TestADatabaseThatCannotBeWrittenStopsDispatch(t *testing.T) {
	w := newServiceWorld(t)
	h := w.manager(1, 1)
	pods := h.startedPods(1)
	w.store.failWith(errors.New("connection refused"))
	w.upstream.enqueueIssue("t1", "issue-1")
	h.dispatch()
	if got := pods[0].pollBatch(); len(got) != 0 {
		t.Fatalf("the pod was handed %v, which the record does not hold", got)
	}
	if code, status, reason := readiness(t, h.podAPI.URL); status != "degraded" || !strings.Contains(reason, "the dispatch record cannot be written: ") {
		t.Fatalf("/readyz = %d %s %q, want degraded naming the dispatch record", code, status, reason)
	}
	if p := h.inventory().Problem; !strings.Contains(p, "connection refused") {
		t.Fatalf("inventory problem = %q, want the database's error", p)
	}
	w.upstream.enqueueIssue("t2", "issue-2")
	h.dispatch()
	if n := w.upstream.claimCount(); n != 1 {
		t.Fatalf("claims = %d while the record cannot be written, want 1", n)
	}

	w.store.failWith(nil)
	if got := pods[0].pollBatch(); !slices.Equal(got, []string{"t1"}) {
		t.Fatalf("the pod got %v once the record was written, want t1", got)
	}
	if st := w.store.task("t1").State; st != core.TaskHanded {
		t.Fatalf("t1 is %q in the record, want handed", st)
	}
	if code, status, _ := readiness(t, h.podAPI.URL); code != http.StatusOK || status != "ok" {
		t.Fatalf("/readyz = %d %s once the record is written, want 200 ok", code, status)
	}
}
