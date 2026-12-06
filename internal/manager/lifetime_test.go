package manager_test

// These tests check that the manager carries out the policy's hold and
// budget decisions on its pods: the pod made idle or deleted, the audit
// record written. The decisions themselves are tested in internal/policy.

import (
	"slices"
	"strings"
	"testing"
	"time"

	"sandbox-manager/internal/manager"
	"sandbox-manager/internal/sandbox/sandboxtest"
)

func TestAPoolPodIsDeletedWhenItsHoldRunsOut(t *testing.T) {
	t.Parallel()
	h := newServiceWorld(t).manager(1, 4, holding(150*time.Millisecond))
	h.upstream.enqueueIn("t1", "issue-1", "")
	a := h.newPod("pool-0")
	a.start()
	a.claimBatch()
	a.report("t1", "complete")
	if inv := h.inventory(); inv.Held != 1 {
		t.Fatalf("a pod whose task ended should be held: %+v", inv)
	}

	time.Sleep(300 * time.Millisecond)
	h.inventory()
	eventually(t, "the paused pod deleted", func() bool { return !h.svc.Has(a.id) })
	if !deletedFor(h, a.id, "hold expired") {
		t.Fatalf("the deletion is not in the audit log: %+v", h.auditRecords())
	}
}

// A pool task with no key leaves its pod idle and running, and the
// workspace's next pool task runs there without a resume.
func TestAPoolPodWithNoKeyIsIdleAndRunning(t *testing.T) {
	t.Parallel()
	h := newServiceWorld(t).manager(1, 4, holding(time.Hour))
	h.upstream.enqueueNoInitiator("t1")
	a := h.newPod("pool-0")
	a.start()
	a.claimBatch()
	a.report("t1", "complete")
	if inv := h.inventory(); inv.Idle != 1 || inv.Held != 0 {
		t.Fatalf("a pod whose keyless task ended should be idle: %+v", inv)
	}
	if sb, _ := h.svc.Get(a.id); sb.State != sandboxtest.Running {
		t.Fatalf("the idle pod's sandbox is %s, want running", sb.State)
	}
	h.upstream.enqueueIn("t2", "issue-2", "")
	if got := a.claimUntil("t2"); !slices.Equal(got, []string{"t2"}) {
		t.Fatalf("another key's task should take the idle pod: %v", got)
	}
	if sb, _ := h.svc.Get(a.id); sb.Generation != 1 {
		t.Fatalf("the idle pod is at generation %d, want 1: never paused", sb.Generation)
	}
}

func TestACleanPodIsDeletedWhenItsHoldRunsOut(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 1, holding(150*time.Millisecond), clean)
	h.upstream.enqueueIn("t1", "issue-1", "")
	a := h.newPod("pool-0")
	a.start()
	a.claimBatch()
	a.report("t1", "complete")

	time.Sleep(300 * time.Millisecond)
	h.inventory()
	eventually(t, "the clean pod deleted", func() bool { return !h.svc.Has(a.id) })
	if !deletedFor(h, a.id, "hold expired") {
		t.Fatalf("the deletion is not in the audit log: %+v", h.auditRecords())
	}
	// The next task of the key gets a new pod.
	h.upstream.enqueueIn("t2", "issue-1", "")
	b := h.newPod("pool-1")
	b.start()
	if got := b.claimBatch(); !slices.Equal(got, []string{"t2"}) {
		t.Fatalf("the key's next task should take a new pod: %v", got)
	}
}

// A held pod is a paused sandbox: it costs no pod, so another key's task is
// not made to wait, and the held pod is not deleted to make room for it.
func TestAPausedHoldIsNotDeletedForTheBudget(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 1, holding(time.Hour))
	h.upstream.enqueueIn("t1", "issue-1", "")
	h.upstream.enqueueIn("t2", "issue-2", "")
	a := h.newPod("pool-0")
	a.start()
	a.claimBatch()
	a.report("t1", "complete")

	// The only pod is held for issue-1 with nothing running, and paused: the
	// budget of one pod has room for a new warm pod, which takes issue-2.
	b := h.newPod("pool-1")
	b.start()
	if got := b.claimBatch(); !slices.Equal(got, []string{"t2"}) {
		t.Fatalf("the task should run on a new warm pod: %v", got)
	}
	if sb, _ := h.svc.Get(a.id); sb.State != sandboxtest.Paused {
		t.Fatalf("the held sandbox is %s, want it kept paused", sb.State)
	}
	if deletedFor(h, a.id, "") {
		t.Fatalf("the held pod was deleted: %+v", h.auditRecords())
	}
}

// deletedFor reports whether the audit log records the pod's deletion with a
// reason containing why.
func deletedFor(h *harness, pod, why string) bool {
	for _, r := range h.auditRecords() {
		if r.Action == "delete" && r.PodID == pod && strings.Contains(r.Reason, why) {
			return true
		}
	}
	return false
}

func TestNegativeLifetimeConfigIsRejected(t *testing.T) {
	t.Parallel()
	for name, opt := range map[string]func(*manager.Config){
		"hold": func(c *manager.Config) { c.HoldTimeout = -time.Second },
		"idle": func(c *manager.Config) { c.PodMaxIdle = -time.Second },
	} {
		cfg := manager.Config{
			MulticaURL: "http://127.0.0.1:1", PAT: harnessPAT,
		}
		opt(&cfg)
		if _, err := manager.New(cfg, nil); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}
