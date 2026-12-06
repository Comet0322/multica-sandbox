package policy_test

import (
	"testing"

	"sandbox-manager/internal/policy"
)

// Load finding 1 (S3): a workspace that may not take another pod, because
// the rest is kept for another workspace's guarantee, must not get one by
// resuming its own idle pod either: a resume runs a pod, like a warm one.
func TestAnIdlePodIsNotResumedPastAnotherWorkspacesGuarantee(t *testing.T) {
	all := []string{"g", "x", "y"}
	run(t, []scenario{
		{
			name: "y's idle pod stays paused while the pods left are kept for g",
			cfg:  budget(4),
			setup: setup(tenant("g", policy.TenantSettings{Guarantee: 2}), tenant("x", plain), tenant("y", plain),
				warmPod("p1", all...), warmPod("p2", all...), warmPod("p3", all...), warmPod("p4", all...)),
			steps: steps(
				runs(1, "p1", poolTask("y1", "y", ""), "p1"),
				[]step{{do: ended("y1"), want: []string{"end-lease y1 (done)", "pause p1 after y1"}}},
				runs(2, "p2", poolTask("x1", "x", ""), "p2"),
				runs(3, "p3", poolTask("x2", "x", ""), "p3"),
				[]step{
					// x runs two; two of the four are kept for g: y may take none.
					{do: requestKinds(pool{live: 3}, poolOnly, nil, "y")},
					{do: info("p1"), want: []string{"idle y/pool since 09:00"}},
					// g may: its claim goes to the warm pod.
					{do: requestKinds(pool{live: 3}, poolOnly, nil, "g"), want: []string{"claim g/pool id=4 pod=p4"}},
				}),
		},
		{
			name: "with room beyond the guarantees, y resumes its idle pod",
			cfg:  budget(5),
			setup: setup(tenant("g", policy.TenantSettings{Guarantee: 2}), tenant("x", plain), tenant("y", plain),
				warmPod("p1", all...), warmPod("p2", all...), warmPod("p3", all...), warmPod("p4", all...)),
			steps: steps(
				runs(1, "p1", poolTask("y1", "y", ""), "p1"),
				[]step{{do: ended("y1"), want: []string{"end-lease y1 (done)", "pause p1 after y1"}}},
				runs(2, "p2", poolTask("x1", "x", ""), "p2"),
				runs(3, "p3", poolTask("x2", "x", ""), "p3"),
				[]step{{do: requestKinds(pool{live: 3}, poolOnly, nil, "y"), want: []string{"claim y/pool id=4 pod=p1"}}},
			),
		},
	})
}
