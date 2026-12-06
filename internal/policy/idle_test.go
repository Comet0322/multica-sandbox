package policy_test

import (
	"testing"
	"time"

	"sandbox-manager/internal/policy"
)

// A pause earns its place only for a key, which a later task resumes. A
// pool task with no key leaves its pod idle and running for its tenant's
// next pool task, within the budget; it is deleted when another claim needs
// its room, or after the maximum idle lifetime. Load: contention paused 270
// pods that nobody resumed, and each next task paid a fresh start.
func TestAnIdlePodRunsForItsTenantWithinTheBudget(t *testing.T) {
	both := []string{"A", "B"}
	run(t, []scenario{
		{
			name:  "a pool task with no key leaves its pod idle and running, not paused",
			setup: setup(tenant("A", plain), warmPod("p1", "A")),
			steps: steps(runs(1, "p1", poolTask("a1", "A", ""), "p1"), []step{
				{do: ended("a1"), want: []string{"end-lease a1 (done)"}},
				{do: info("p1"), want: []string{"idle A/pool since 09:00"}},
			}),
		},
		{
			name:  "the tenant's next pool task runs on its idle pod before a warm one, with no resume",
			cfg:   budget(3),
			setup: setup(tenant("A", plain), warmPod("p1", "A"), warmPod("p2", "A")),
			steps: steps(runs(1, "p1", poolTask("a1", "A", ""), "p1"), []step{
				{do: ended("a1"), want: []string{"end-lease a1 (done)"}},
				{do: requestKinds(pool{live: 2}, poolOnly, nil, "A"), want: []string{"claim A/pool id=2 pod=p1"}},
				{do: claimed(2, poolTask("a2", "A", "issue:2")), want: []string{"place a2 pod=p1"}},
				{do: info("p2"), want: []string{"warm"}},
			}),
		},
		{
			name:  "with the budget full, a tenant with a queued task has the idle pod deleted for its room",
			cfg:   budget(2),
			setup: setup(tenant("A", plain), tenant("B", plain), warmPod("p1", both...), warmPod("p2", both...)),
			steps: steps(
				runs(1, "p1", poolTask("a1", "A", ""), "p1"),
				runs(2, "p2", poolTask("b1", "B", ""), "p2"),
				[]step{
					{do: ended("a1"), want: []string{"end-lease a1 (done)"}},
					{do: pending("B", policy.KindPool, queued("b2", 0, 0))},
					{do: requestKinds(full(2), poolOnly, nil, "B"), want: []string{"delete p1 (idle, its room taken for queued work)"}},
					// Its room is the pool's to fill: the next round asks for a pod.
					{do: requestKinds(pool{live: 1}, poolOnly, nil, "B"), want: []string{"acquire"}},
				}),
		},
		{
			name:  "an idle pod is not deleted while a starting pod will take the queued task",
			cfg:   budget(2),
			setup: setup(tenant("A", plain), tenant("B", plain), warmPod("p1", both...), warmPod("p2", both...)),
			steps: steps(
				runs(1, "p1", poolTask("a1", "A", ""), "p1"),
				runs(2, "p2", poolTask("b1", "B", ""), "p2"),
				[]step{
					{do: ended("a1"), want: []string{"end-lease a1 (done)"}},
					{do: pending("B", policy.KindPool, queued("b2", 0, 0))},
					{do: requestKinds(pool{live: 2, starting: 1, noCapacity: true}, poolOnly, nil, "B")},
				}),
		},
		{
			name:  "a probe, with nothing queued, deletes no idle pod",
			cfg:   budget(2),
			setup: setup(tenant("A", plain), tenant("B", plain), warmPod("p1", both...), warmPod("p2", both...)),
			steps: steps(
				runs(1, "p1", poolTask("a1", "A", ""), "p1"),
				runs(2, "p2", poolTask("b1", "B", ""), "p2"),
				[]step{
					{do: ended("a1"), want: []string{"end-lease a1 (done)"}},
					{do: requestKinds(full(2), poolOnly, nil, "B")},
				}),
		},
		{
			name: "a tenant that may take no pod deletes no idle pod for one",
			cfg:  budget(3),
			setup: setup(tenant("A", plain), tenant("B", plain), tenant("G", policy.TenantSettings{Guarantee: 2}),
				warmPod("p1", "A", "B", "G"), warmPod("p2", "A", "B", "G"), warmPod("p3", "A", "B", "G")),
			steps: steps(
				runs(1, "p1", poolTask("a1", "A", ""), "p1"),
				[]step{{do: ended("a1"), want: []string{"end-lease a1 (done)"}}},
				runs(2, "p2", poolTask("b1", "B", ""), "p2"),
				[]step{
					{do: pending("B", policy.KindPool, queued("b2", 0, 0))},
					// B runs one; two of the three are kept for G.
					{do: requestKinds(full(3), poolOnly, nil, "B")},
				}),
		},
		{
			name:  "the key's held pod resumes in place of the idle pod the claim was made against",
			cfg:   budget(2),
			setup: setup(tenant("A", plain), warmPod("p1", "A"), warmPod("p2", "A")),
			steps: steps(
				runs(1, "p1", poolTask("a1", "A", "issue:1"), "p1"),
				runs(2, "p2", poolTask("a2", "A", ""), "p2"),
				[]step{
					{do: ended("a1"), want: []string{"end-lease a1 (done)", "pause p1 after a1"}},
					{do: ended("a2"), want: []string{"end-lease a2 (done)"}},
					{do: requestKinds(pool{live: 2}, poolOnly, nil, "A"), want: []string{"claim A/pool id=3 pod=p2"}},
					{do: claimed(3, poolTask("a3", "A", "issue:1")), want: []string{
						"delete p2 (a paused pod resumes in its place)", "place a3 pod=p1", "resume p1"}},
				}),
		},
		{
			name:  "a held pod whose hold ended is deleted: nobody resumes it any more",
			setup: setup(tenant("A", plain), warmPod("p1", "A")),
			steps: steps(runs(1, "p1", poolTask("a1", "A", "issue:1"), "p1"), []step{
				{do: ended("a1"), want: []string{"end-lease a1 (done)", "pause p1 after a1"}},
				{after: 10 * time.Minute, do: tick(), want: []string{"delete p1 (hold expired)"}},
			}),
		},
		{
			name:  "idle pods take their tenant's queued pool tasks from what is wanted",
			setup: setup(tenant("A", plain), warmPod("p1", "A"), warmPod("p2", "A")),
			steps: steps(
				runs(1, "p1", poolTask("a1", "A", ""), "p1"),
				runs(2, "p2", poolTask("a2", "A", ""), "p2"),
				[]step{
					{do: ended("a1"), want: []string{"end-lease a1 (done)"}},
					{do: pending("A", policy.KindPool, queued("a3", 0, 0), queued("a4", 0, 0))},
					{do: wanted("A"), want: []string{"1"}},
				}),
		},
	})
}
