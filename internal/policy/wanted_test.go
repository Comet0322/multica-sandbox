package policy_test

import (
	"fmt"
	"testing"

	"sandbox-manager/internal/policy"
)

func wanted(tenants ...string) func(*policy.Policy) []string {
	return func(p *policy.Policy) []string {
		return []string{fmt.Sprint(p.Wanted(tenants, []policy.Kind{policy.KindPool, policy.KindClean}))}
	}
}

func TestWantedCountsTheQueuedTasksBeyondTheWarmPods(t *testing.T) {
	run(t, []scenario{
		{
			name:  "five tasks queued and one warm pod want four more pods",
			setup: setup(tenant("A", plain), warmPod("p1", "A")),
			steps: []step{
				{do: pending("A", policy.KindPool, queued("a1", 0, 0), queued("a2", 0, 0), queued("a3", 0, 0))},
				{do: pending("A", policy.KindClean, queued("a4", 0, 0), queued("a5", 0, 0))},
				{do: wanted("A"), want: []string{"4"}},
			},
		},
		{
			name:  "a quota caps what a tenant wants, and a claim in flight is counted once",
			setup: setup(tenant("A", policy.TenantSettings{Quota: 2}), tenant("B", plain), warmPod("p1", "A", "B")),
			steps: []step{
				{do: pending("A", policy.KindPool, queued("a1", 0, 0), queued("a2", 0, 0), queued("a3", 0, 0))},
				{do: pending("B", policy.KindPool, queued("b1", 0, 0))},
				{do: requestKinds(pool{live: 1}, []policy.Kind{policy.KindPool}, nil, "A"), want: []string{"claim A/pool id=1 pod=p1"}},
				// A: two within its quota, one of them claimed against p1; B: one.
				{do: wanted("A", "B"), want: []string{"2"}},
			},
		},
		{
			name:  "nothing queued wants nothing",
			setup: setup(tenant("A", plain), warmPod("p1", "A")),
			steps: []step{{do: wanted("A"), want: []string{"0"}}},
		},
	})
}
