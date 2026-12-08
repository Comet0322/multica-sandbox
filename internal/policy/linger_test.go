package policy_test

import (
	"testing"
	"time"

	"sandbox-manager/internal/policy"
)

func linger(d time.Duration, maxPods int) func(*policy.Config) {
	return func(c *policy.Config) { c.Linger, c.MaxPods = d, maxPods }
}

func TestLingeringPods(t *testing.T) {
	run(t, []scenario{
		{
			name:  "a task of the key runs on its lingering pod with no resume",
			cfg:   linger(5*time.Minute, 3),
			setup: setup(tenant("A", plain), warmPod("p1", "A"), warmPod("p2", "A")),
			steps: steps(runs(1, "p1", poolTask("a1", "A", "issue:1"), "p1"), []step{
				{do: ended("a1"), want: []string{"end-lease a1 (done)"}},
				{do: info("p1"), want: []string{"lingering A/pool key=issue:1 until 09:05"}},
				{after: time.Minute, do: requestKinds(pool{live: 2}, poolOnly, nil, "A"), want: []string{"claim A/pool id=2 pod=p2"}},
				{do: claimed(2, poolTask("a2", "A", "issue:1")), want: []string{"place a2 pod=p1", "closed claim=2 pod=p2"}},
				{do: info("p1"), want: []string{"running A/pool key=issue:1"}},
			}),
		},
		{
			name:  "a lingering pod is paused and held when its linger ends",
			cfg:   linger(5*time.Minute, 3),
			setup: setup(tenant("A", plain), warmPod("p1", "A")),
			steps: steps(runs(1, "p1", poolTask("a1", "A", "issue:1"), "p1"), []step{
				{do: ended("a1"), want: []string{"end-lease a1 (done)"}},
				{after: 4 * time.Minute, do: tick()},
				{after: time.Minute, do: tick(), want: []string{"pause p1"}},
				{do: info("p1"), want: []string{"held A/pool key=issue:1 until 09:15"}},
				{after: 10 * time.Minute, do: tick(), want: []string{"delete p1 (hold expired)"}},
			}),
		},
		{
			name:  "with the budget full, the claim is made against the lingering pod and its key's task runs there",
			cfg:   linger(time.Hour, 1),
			setup: setup(tenant("A", plain), warmPod("p1", "A")),
			steps: steps(runs(1, "p1", poolTask("a1", "A", "issue:1"), "p1"), []step{
				{do: ended("a1"), want: []string{"end-lease a1 (done)"}},
				{do: pending("A", policy.KindPool, queued("a2", 0, 0))},
				{do: requestKinds(full(1), poolOnly, nil, "A"), want: []string{"claim A/pool id=2 pod=p1"}},
				{do: claimed(2, poolTask("a2", "A", "issue:1")), want: []string{"place a2 pod=p1"}},
			}),
		},
		{
			name:  "another key's task claimed against a lingering pod waits, and the pod is paused for it",
			cfg:   linger(time.Hour, 1),
			setup: setup(tenant("A", plain), warmPod("p1", "A")),
			steps: steps(runs(1, "p1", poolTask("a1", "A", "issue:1"), "p1"), []step{
				{do: ended("a1"), want: []string{"end-lease a1 (done)"}},
				{do: pending("A", policy.KindPool, queued("a2", 0, 0))},
				{do: requestKinds(full(1), poolOnly, nil, "A"), want: []string{"claim A/pool id=2 pod=p1"}},
				{do: claimed(2, poolTask("a2", "A", "issue:2")), want: []string{"closed claim=2 pod=p1"}},
				{do: requestKinds(full(1), poolOnly, nil, "A"), want: []string{"pause p1"}},
				{do: requestKinds(pool{live: 0}, poolOnly, nil, "A"), want: []string{"acquire"}},
			}),
		},
		{
			name:  "a lingering pod is paused, not deleted, for queued work when the budget is full",
			cfg:   linger(time.Hour, 1),
			setup: setup(tenant("A", plain), tenant("B", plain), warmPod("p1", "A")),
			steps: steps(runs(1, "p1", poolTask("a1", "A", "issue:1"), "p1"), []step{
				{do: ended("a1"), want: []string{"end-lease a1 (done)"}},
				{do: pending("B", policy.KindClean, queued("b1", 0, 0))},
				{do: requestKinds(full(1), cleanOnly, nil, "B"), want: []string{"pause p1"}},
				{do: info("p1"), want: []string{"held A/pool key=issue:1 until 09:10"}},
				{do: requestKinds(pool{live: 0}, cleanOnly, nil, "B"), want: []string{"acquire"}},
			}),
		},
		{
			name:  "a lingering pod is paused for a task waiting for a pod",
			cfg:   linger(time.Hour, 1),
			setup: setup(tenant("A", plain), tenant("B", plain), warmPod("p1", "A")),
			steps: steps(runs(1, "p1", poolTask("a1", "A", "issue:1"), "p1"), []step{
				{do: ended("a1"), want: []string{"end-lease a1 (done)"}},
				{do: restoredTask(cleanTask("b1", "B", ""))},
				{do: requestKinds(full(1), cleanOnly, nil, "B"), want: []string{"pause p1"}},
			}),
		},
		{
			name:  "a pod with no key does not linger",
			cfg:   linger(5*time.Minute, 3),
			setup: setup(tenant("A", plain), warmPod("p1", "A")),
			steps: steps(runs(1, "p1", poolTask("a1", "A", ""), "p1"), []step{
				{do: ended("a1"), want: []string{"end-lease a1 (done)"}},
				{do: info("p1"), want: []string{"idle A/pool since 09:00"}},
			}),
		},
	})
}
