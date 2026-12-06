package manager_test

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"sandbox-manager/internal/manager"
)

// oomMessage is what the service says of a sandbox whose pod it lost to the
// memory limit.
const oomMessage = "the sandbox's pod ran out of memory (limit 1Gi)"

func (h *harness) dispatchView() manager.DispatchView {
	h.t.Helper()
	resp, err := http.Get(h.admin.URL + "/v1/dispatch")
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		h.t.Fatalf("dispatch status %d", resp.StatusCode)
	}
	var v manager.DispatchView
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		h.t.Fatal(err)
	}
	return v
}

func TestDispatchViewShowsTargetAndActualPods(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 2)
	pod := h.newPod("pool-0")
	leaseOne(t, h, pod, "t1")
	h.newPod("pool-1").start()

	v := h.dispatchView()
	if v.Pool.Live != 2 || v.Pool.Max != 2 || v.Pool.Running != 1 || v.Pool.Warm != 1 {
		t.Fatalf("pool %+v, want 2 live of 2, one running and one warm", v.Pool)
	}
	if len(v.Workspaces) != 1 {
		t.Fatalf("workspaces %+v", v.Workspaces)
	}
	w := v.Workspaces[0]
	if w.OccupiedPods != 1 || w.RunningPods != 1 || w.HoldingPods != 0 || w.TargetPods != 1 || w.Leased != 1 || w.Weight != 1 {
		t.Fatalf("workspace share %+v", w)
	}
	if v.Totals.OccupiedPods != 1 || v.Totals.UnoccupiedPods != 1 {
		t.Fatalf("totals %+v", v.Totals)
	}
	if len(v.Pods) != 2 {
		t.Fatalf("pods %+v", v.Pods)
	}
	byPhase := map[string]manager.DispatchPod{}
	for _, p := range v.Pods {
		byPhase[p.Phase] = p
	}
	if p := byPhase[manager.PodRunning]; p.ID != pod.id || p.WorkspaceID != w.WorkspaceID || p.Kind != "pool" || p.Key != "issue:issue-t1" || p.TaskID != "t1" {
		t.Fatalf("the running pod %+v", p)
	}
	if p, ok := byPhase[manager.PodWarm]; !ok || p.WorkspaceID != "" || p.Kind != "" {
		t.Fatalf("the warm pod %+v", p)
	}
}

// The dispatch view shows each pod in its phase, a failed pod with its
// reason, and why pods cannot be created.
func TestDispatchViewShowsEveryPodPhaseAndCreationFailures(t *testing.T) {
	t.Parallel()
	w := newServiceWorld(t)
	h := w.manager(6, 6, holding(time.Hour))
	pods := h.startedPods(5) // the sixth never calls in: starting

	h.upstream.enqueueIssue("t1", "issue-1")
	running := h.runTask("t1", pods)
	h.upstream.enqueueIssue("t4", "issue-4")
	doomed := h.runTask("t4", pods)
	h.upstream.enqueueIssue("t2", "issue-2")
	held := h.runTask("t2", pods)
	// A pause in flight still takes a pod: the budget stays full, and no warm
	// pod is made beside the pods that pause.
	w.svc.Hold(true, false)
	held.report("t2", "complete")
	h.upstream.enqueueNoInitiator("t3")
	idle := h.runTask("t3", pods)
	idle.report("t3", "complete")

	// The service cannot create the pod that would replace the failed one.
	w.svc.FailCreates(true)
	h.losePod(doomed, oomMessage)
	eventually(t, "t4 failed", func() bool { _, ok := h.upstream.failureOf("t4"); return ok })
	if why, _ := h.upstream.failureOf("t4"); why != "the pod running this task was lost: "+oomMessage {
		t.Fatalf("t4 failed with %q", why)
	}
	eventually(t, "the creation failure shown", func() bool { return h.dispatchView().Pool.Problem != "" })

	v := h.dispatchView()
	phase := map[string]manager.DispatchPod{}
	for _, p := range v.Pods {
		phase[p.ID] = p
	}
	for p, want := range map[*simPod]string{running: manager.PodRunning, held: manager.PodHeld, idle: manager.PodIdle, doomed: manager.PodFailed} {
		if got := phase[p.id].Phase; got != want {
			t.Errorf("pod %s: %s, want %s", p.id, got, want)
		}
	}
	if p := phase[held.id]; p.Key != "issue:issue-2" || p.HoldRemainingSeconds <= 0 || p.TaskID != "" {
		t.Errorf("the held pod %+v, want its key and its hold's countdown", p)
	}
	if p := phase[doomed.id]; p.Reason != oomMessage {
		t.Errorf("the failed pod %+v, want its reason", p)
	}
	if v.Pool.Running != 1 || v.Pool.Held != 1 || v.Pool.Idle != 1 || v.Pool.Failed != 1 || v.Pool.Warm != 1 || v.Pool.Starting != 1 {
		t.Errorf("pool %+v, want one pod in each phase", v.Pool)
	}
	if !strings.Contains(v.Pool.Problem, "record the sandbox failed") {
		t.Errorf("problem %q, want the creation failure's reason", v.Pool.Problem)
	}
	// Newest first: the creations the service refused (it is asked again at
	// every poll), then the pod's loss.
	f := v.Pool.Failures
	if len(f) < 2 || f[0].Phase != "create" || f[0].Kind != "api" {
		t.Fatalf("failures %+v, want the creation failures first", f)
	}
	if loss := f[len(f)-1]; loss.Kind != "deleted" || loss.Phase != "run" || loss.Pod != doomed.id || loss.What != oomMessage || v.Pool.FailureCounts["deleted"] != 1 {
		t.Errorf("failures %+v, counts %v; want the pod's loss last", f, v.Pool.FailureCounts)
	}
	if v.Pool.Broken != "" {
		t.Errorf("broken %q with pods starting", v.Pool.Broken)
	}
}

func TestDispatchPageReadsTheViewItself(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 1)
	resp, err := http.Get(h.admin.URL + "/dispatch")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("page: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	page := string(body)
	if !strings.Contains(page, `fetch("v1/dispatch"`) || !strings.Contains(page, "10000") {
		t.Fatal("the page must read /v1/dispatch every 10 seconds")
	}
	for _, shown := range []string{"warm", "starting", "running", "held", "idle", "failed", "Pods cannot be created or started", "p.reason", "p.kind"} {
		if !strings.Contains(page, shown) {
			t.Errorf("the page does not show %q", shown)
		}
	}
	for _, gone := range []string{"resetting", "slots", "binding"} {
		if strings.Contains(page, gone) {
			t.Errorf("the page still shows %q", gone)
		}
	}
}

func TestDispatchPageIsServedFreshUnderItsPolicy(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 1)
	resp, err := http.Get(h.admin.URL + "/dispatch")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if got := resp.Header.Get("Content-Type"); got != "text/html; charset=utf-8" {
		t.Errorf("Content-Type %q", got)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control %q, want no-store", got)
	}
	if got := resp.Header.Get("Content-Security-Policy"); !strings.HasPrefix(got, "default-src 'none';") || !strings.Contains(got, "connect-src 'self'") {
		t.Errorf("Content-Security-Policy %q", got)
	}
	if !strings.HasPrefix(string(body), "<!doctype html>") {
		t.Errorf("the body is not the page: %.40q", body)
	}
}

func TestDispatchViewListsEachWorkspacesTasks(t *testing.T) {
	t.Parallel()
	// Room for the warm pods made while first is paused: its resume needs a pod.
	h := newServiceWorld(t).manager(2, 5)
	first := h.newPod("pool-0")
	leaseOne(t, h, first, "t1")
	if code := first.report("t1", "complete"); code != http.StatusOK {
		t.Fatalf("complete: %d", code)
	}
	second := h.newPod("pool-1")
	h.upstream.enqueue("t2")
	second.start()
	h.runTask("t2", []*simPod{first, second})
	h.upstream.enqueue("t3")
	h.dispatch()

	v := h.dispatchView()
	states := map[string]manager.DispatchTask{}
	for _, task := range v.Workspaces[0].Tasks {
		states[task.ID] = task
	}
	if s := states["t1"]; s.State != manager.TaskEnded || s.EndReason == "" || s.StartedAt == nil || s.PodName != first.id {
		t.Fatalf("t1 %+v, want ended on %s with its reason", s, first.id)
	}
	if s := states["t2"]; s.State != manager.TaskRunning || s.PodName == "" {
		t.Fatalf("t2 %+v, want running on a pod", s)
	}
	if s := states["t3"]; s.State == "" || s.State == manager.TaskEnded {
		t.Fatalf("t3 %+v, want it waiting or under way", s)
	}
}
