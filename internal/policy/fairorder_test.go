package policy_test

import (
	"testing"
	"time"

	"sandbox-manager/internal/policy"
)

// Load finding (contention): fair order compared the standing before the
// claim, so in whole pods a weight-2 tenant tied with a weight-1 tenant at
// half its excess, and the tie went to the older task. The next claim goes
// to the tenant that would stand lowest beyond its guarantee per unit of
// weight after it.
func TestFairOrderComparesTheStandingAfterTheClaim(t *testing.T) {
	all := []string{"a", "b"}
	run(t, []scenario{
		{
			name: "a at weight 2 with 2 beyond its guarantee goes before b at weight 1 with 1, though b's task is older",
			setup: setup(tenant("a", policy.TenantSettings{Weight: 2}), tenant("b", plain),
				warmPod("p1", all...), warmPod("p2", all...), warmPod("p3", all...), warmPod("p4", all...)),
			steps: steps(
				runs(1, "p1", poolTask("a1", "a", ""), "p1"),
				runs(2, "p2", poolTask("a2", "a", ""), "p2"),
				runs(3, "p3", poolTask("b1", "b", ""), "p3"),
				[]step{
					{do: pending("a", policy.KindPool, queued("a3", 0, 0))},
					{do: pending("b", policy.KindPool, queued("b2", 0, time.Hour))},
					{do: requestKinds(pool{live: 4}, poolOnly, nil, "a", "b"), want: []string{"claim a/pool id=4 pod=p4"}},
				}),
		},
		{
			name: "at a tie after the claim, the older task still wins",
			setup: setup(tenant("a", policy.TenantSettings{Weight: 2}), tenant("b", plain),
				warmPod("p1", all...), warmPod("p2", all...), warmPod("p3", all...)),
			steps: steps(
				runs(1, "p1", poolTask("a1", "a", ""), "p1"),
				[]step{
					// a would stand at 2/2, b at 1/1.
					{do: pending("a", policy.KindPool, queued("a2", 0, 0))},
					{do: pending("b", policy.KindPool, queued("b1", 0, time.Hour))},
					{do: requestKinds(pool{live: 3}, poolOnly, nil, "a", "b"), want: []string{"claim b/pool id=2 pod=p2"}},
				}),
		},
	})
}
