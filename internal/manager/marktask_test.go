package manager_test

import (
	"slices"
	"testing"

	"sandbox-manager/internal/sandbox"
)

// The sandbox a pod picks a task up on names the task in its metadata
// before the pod gets it, so the sandbox gateway can tell from the pod's
// address which task it runs.
func TestThePodsSandboxNamesTheTaskItRuns(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 1)
	h.upstream.enqueue("t1")
	p := h.newPod("pool-0")
	p.start()
	if got := p.claimBatch(); !slices.Equal(got, []string{"t1"}) {
		t.Fatalf("claim: %v", got)
	}
	sb, ok := h.svc.Get(p.id)
	if !ok || sb.Metadata[sandbox.RemoteTaskKey] != "t1" {
		t.Fatalf("sandbox %s metadata %v, want the task t1", p.id, sb.Metadata)
	}
}
