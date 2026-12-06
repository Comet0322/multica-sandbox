package policy_test

import (
	"testing"
	"time"

	"sandbox-manager/internal/policy"
)

// Load finding (contention, 315 to 318 s): a pod started in the room an idle
// pod left counted for no tenant, so e's burst, at 0 pods, stayed first in
// fair order while its pods started, and each claim for it deleted another
// idle pod, two of them a's while a was under its share with tasks queued.
// The pod counts for the tenant its room was made for until a pod is
// acquired, in fair order and in which idle pod goes.
func TestAPodStartingCountsForTheTenantItsRoomWasMadeFor(t *testing.T) {
	all := []string{"a", "b", "e"}
	pods := func(ids ...string) func(*policy.Policy) {
		var fns []func(*policy.Policy)
		for _, id := range ids {
			fns = append(fns, warmPod(id, all...))
		}
		return setup(fns...)
	}
	run(t, []scenario{
		{
			name:  "once a pod starts for e, a under its share keeps its next idle pod",
			cfg:   budget(3),
			setup: setup(tenant("a", policy.TenantSettings{Weight: 2}), tenant("e", plain), pods("p1", "p2", "p3")),
			steps: steps(
				runs(1, "p1", poolTask("a1", "a", ""), "p1"),
				runs(2, "p2", poolTask("a2", "a", ""), "p2"),
				runs(3, "p3", poolTask("a3", "a", ""), "p3"),
				[]step{
					{do: pending("a", policy.KindPool, queued("a4", 0, 0), queued("a5", 0, 0))},
					{do: pending("e", policy.KindPool, queued("e1", 0, time.Minute), queued("e2", 0, time.Minute), queued("e3", 0, time.Minute))},
					// a would stand at 3/2 beyond its guarantee, e at 1/1: e first.
					{do: ended("a1"), want: []string{"end-lease a1 (done)"}},
					{do: requestKinds(full(3), poolOnly, nil, "a", "e"), want: []string{"delete p1 (idle, its room taken for queued work)"}},
					// e's pod starts: e would stand at 2/1, a at 2/2. Counted for
					// no one, e would tie a at 1 and win on its older task.
					{do: ended("a2"), want: []string{"end-lease a2 (done)"}},
					{do: requestKinds(pool{live: 3, starting: 1, noCapacity: true}, poolOnly, nil, "a", "e"), want: []string{"claim a/pool id=4 pod=p2"}},
				}),
		},
		{
			name:  "the pod counts until a pod is acquired; then e is first again for it",
			cfg:   budget(3),
			setup: setup(tenant("a", policy.TenantSettings{Weight: 2}), tenant("e", plain), pods("p1", "p2", "p3")),
			steps: steps(
				runs(1, "p1", poolTask("a1", "a", ""), "p1"),
				runs(2, "p2", poolTask("a2", "a", ""), "p2"),
				runs(3, "p3", poolTask("a3", "a", ""), "p3"),
				[]step{
					{do: pending("a", policy.KindPool, queued("a4", 0, time.Minute))},
					{do: pending("e", policy.KindPool, queued("e1", 0, 0), queued("e2", 0, 0))},
					{do: ended("a1"), want: []string{"end-lease a1 (done)"}},
					{do: requestKinds(full(3), poolOnly, nil, "a", "e"), want: []string{"delete p1 (idle, its room taken for queued work)"}},
					{do: acquired("p4", all...)},
					{do: requestKinds(pool{live: 3}, poolOnly, nil, "a", "e"), want: []string{"claim e/pool id=4 pod=p4"}},
				}),
		},
		{
			name: "the idle pod that goes is of the tenant that stands highest, not the one idle longest",
			cfg:  budget(6),
			setup: setup(tenant("a", policy.TenantSettings{Weight: 2}), tenant("b", plain), tenant("e", plain),
				pods("p1", "p2", "p3", "p4", "p5", "p6")),
			steps: steps(
				runs(1, "p1", poolTask("a1", "a", ""), "p1"),
				runs(2, "p2", poolTask("a2", "a", ""), "p2"),
				runs(3, "p3", poolTask("a3", "a", ""), "p3"),
				runs(4, "p4", poolTask("b1", "b", ""), "p4"),
				runs(5, "p5", poolTask("b2", "b", ""), "p5"),
				runs(6, "p6", poolTask("b3", "b", ""), "p6"),
				[]step{
					{do: ended("a1"), want: []string{"end-lease a1 (done)"}},
					{after: time.Minute, do: ended("b1"), want: []string{"end-lease b1 (done)"}},
					{do: pending("a", policy.KindPool, queued("a4", 0, 0))},
					{do: pending("b", policy.KindPool, queued("b4", 0, 0))},
					{do: pending("e", policy.KindPool, queued("e1", 0, time.Hour))},
					// e would stand at 1, a at 3/2, b at 3: e first, and b's idle
					// pod goes though a's was idle longer.
					{do: requestKinds(full(6), poolOnly, nil, "a", "b", "e"), want: []string{"delete p4 (idle, its room taken for queued work)"}},
				}),
		},
		{
			// Contention, 381 and 407 s: c's and e's idle pods were deleted for
			// b while pods started for no one were on their way.
			name:  "a pod starting for no one is the first claimant's: no idle pod goes for it",
			cfg:   budget(3),
			setup: setup(tenant("b", plain), tenant("e", plain), pods("p1", "p2", "p3")),
			steps: steps(
				runs(1, "p1", poolTask("e1", "e", ""), "p1"),
				runs(2, "p2", poolTask("e2", "e", ""), "p2"),
				runs(3, "p3", poolTask("b1", "b", "issue:1"), "p3"),
				[]step{
					{do: ended("b1"), want: []string{"end-lease b1 (done)", "pause p3 after b1"}},
					{do: ended("e1"), want: []string{"end-lease e1 (done)"}},
					{do: pending("b", policy.KindPool, queued("b2", 0, time.Minute), queued("b3", 0, time.Minute))},
					{do: pending("e", policy.KindPool, queued("e3", 0, 0))},
					// b at 0 is first; the pod starting in p3's room will be its,
					// though it does not cover all the work in sight.
					{do: requestKinds(pool{live: 3, starting: 1, noCapacity: true}, poolOnly, nil, "b", "e"), want: []string{"claim e/pool id=4 pod=p1"}},
				}),
		},
	})
}
