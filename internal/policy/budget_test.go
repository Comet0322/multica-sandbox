package policy_test

import (
	"testing"
	"time"

	"sandbox-manager/internal/policy"
)

// budget is a policy with a budget of n pods.
func budget(n int) func(*policy.Config) { return func(c *policy.Config) { c.MaxPods = n } }

var (
	poolOnly  = []policy.Kind{policy.KindPool}
	cleanOnly = []policy.Kind{policy.KindClean}
)

// full is the pool when it has no pod to give, none is starting, and live
// pods are alive.
func full(live int) pool { return pool{live: live, noCapacity: true} }

// heldAndIdle leaves A with p1 idle (no key), running, and p2 held pool
// and p3 held clean, both paused.
func heldAndIdle() []step {
	return steps(
		runs(1, "p1", poolTask("a1", "A", ""), "p1"),
		runs(2, "p2", poolTask("a2", "A", "issue:2"), "p2"),
		runs(3, "p3", cleanTask("a3", "A", "issue:3"), "p3"),
		[]step{
			{do: ended("a1"), want: []string{"end-lease a1 (done)"}},
			{after: time.Minute, do: ended("a2"), want: []string{"end-lease a2 (done)", "pause p2 after a2"}},
			{after: time.Minute, do: ended("a3"), want: []string{"end-lease a3 (done)", "pause p3 after a3"}},
		})
}

func TestAPodIsReadyBeforeEachClaim(t *testing.T) {
	run(t, []scenario{
		{
			name:  "with no ready pod, a pod is asked for and nothing is claimed",
			setup: setup(tenant("A", plain)),
			steps: []step{{do: request(pool{live: 0}, "A"), want: []string{"acquire"}}},
		},
		{
			name:  "while a pod is starting nothing is deleted to make room",
			cfg:   budget(1),
			setup: setup(tenant("A", plain), warmPod("p1", "A")),
			steps: steps(runs(1, "p1", poolTask("a1", "A", "issue:1"), "p1"), []step{
				{do: ended("a1"), want: []string{"end-lease a1 (done)", "pause p1 after a1"}},
				{do: requestKinds(pool{live: 2, starting: 1, noCapacity: true}, cleanOnly, nil, "A")},
			}),
		},
		{
			name:  "while the budget has room nothing is deleted: creation backs off",
			cfg:   budget(3),
			setup: setup(tenant("A", plain), warmPod("p1", "A")),
			steps: steps(runs(1, "p1", poolTask("a1", "A", "issue:1"), "p1"), []step{
				{do: ended("a1"), want: []string{"end-lease a1 (done)", "pause p1 after a1"}},
				{do: requestKinds(full(1), cleanOnly, nil, "A")},
			}),
		},
		{
			name:  "a claim that returns nothing releases its pod, which stays warm",
			setup: setup(tenant("A", plain), warmPod("p1", "A")),
			steps: []step{
				{do: requestKinds(pool{live: 1}, poolOnly, nil, "A"), want: []string{"claim A/pool id=1 pod=p1"}},
				{do: claimedNothing(1), want: []string{"closed claim=1 pod=p1"}},
				{do: info("p1"), want: []string{"warm"}},
			},
		},
		{
			name:  "a pool claim is made against the tenant's idle pod before a warm one",
			setup: setup(tenant("A", plain), warmPod("p1", "A"), warmPod("p2", "A")),
			steps: steps(runs(1, "p1", poolTask("a1", "A", ""), "p1"), []step{
				{do: ended("a1"), want: []string{"end-lease a1 (done)"}},
				{do: requestKinds(pool{live: 2}, poolOnly, nil, "A"), want: []string{"claim A/pool id=2 pod=p1"}},
			}),
		},
		{
			name:  "a clean claim is made against a warm pod only",
			setup: setup(tenant("A", plain), warmPod("p1", "A"), warmPod("p2", "A")),
			steps: steps(runs(1, "p1", poolTask("a1", "A", ""), "p1"), []step{
				{do: ended("a1"), want: []string{"end-lease a1 (done)"}},
				{do: requestKinds(pool{live: 2}, cleanOnly, nil, "A"), want: []string{"claim A/clean id=2 pod=p2"}},
			}),
		},
		{
			name:  "a warm pod is only given to a tenant its daemon registered for",
			setup: setup(tenant("A", plain), tenant("B", plain), warmPod("p1", "A")),
			steps: []step{
				{do: requestKinds(pool{live: 1}, poolOnly, nil, "B"), want: []string{"acquire"}},
			},
		},
	})
}

func TestPausedPodsTakeNoRoom(t *testing.T) {
	run(t, []scenario{
		{
			name:  "held pods are paused, and no paused pod is deleted when the budget is full",
			cfg:   budget(3),
			setup: setup(tenant("A", plain), tenant("B", plain), warmPod("p1", "A"), warmPod("p2", "A"), warmPod("p3", "A")),
			steps: steps(heldAndIdle(), []step{
				{do: info("p1"), want: []string{"idle A/pool since 09:00"}},
				{do: info("p2"), want: []string{"held A/pool key=issue:2 until 09:11"}},
				{do: pending("B", policy.KindClean, queued("b1", 0, 0))},
				{do: requestKinds(full(3), cleanOnly, nil, "B"), want: []string{"delete p1 (idle, its room taken for queued work)"}},
				{do: requestKinds(full(3), cleanOnly, nil, "B")},
			}),
		},
		{
			name:  "paused pods leave the budget's room to new pods",
			cfg:   budget(3),
			setup: setup(tenant("A", plain), warmPod("p1", "A"), warmPod("p2", "A"), warmPod("p3", "A")),
			steps: steps(heldAndIdle(), []step{
				{do: requestKinds(pool{live: 1}, cleanOnly, nil, "A"), want: []string{"acquire"}},
			}),
		},
		{
			name:  "a running pod is never deleted",
			cfg:   budget(1),
			setup: setup(tenant("A", plain), warmPod("p1", "A")),
			steps: steps(runs(1, "p1", poolTask("a1", "A", ""), "p1"), []step{
				{do: requestKinds(full(1), poolOnly, nil, "A")},
			}),
		},
		{
			name:  "with the budget full, the warm pod a claim was made against gives way to its key's held pod",
			cfg:   budget(2),
			setup: setup(tenant("A", plain), warmPod("p1", "A"), warmPod("p2", "A")),
			steps: steps(runs(1, "p1", poolTask("a1", "A", "issue:1"), "p1"), []step{
				{do: ended("a1"), want: []string{"end-lease a1 (done)", "pause p1 after a1"}},
				// p2 and another pod run: no room to resume p1 beside them.
				{do: requestKinds(pool{live: 2}, poolOnly, nil, "A"), want: []string{"claim A/pool id=2 pod=p2"}},
				{do: claimed(2, poolTask("a2", "A", "issue:1")), want: []string{
					"delete p2 (a paused pod resumes in its place)", "place a2 pod=p1", "resume p1"}},
				{do: info("p1"), want: []string{"running A/pool key=issue:1"}},
				{do: info("p2"), want: []string{"unknown"}},
			}),
		},
		{
			name:  "with room in the budget, the warm pod stays warm beside the resumed one",
			cfg:   budget(3),
			setup: setup(tenant("A", plain), warmPod("p1", "A"), warmPod("p2", "A")),
			steps: steps(runs(1, "p1", poolTask("a1", "A", "issue:1"), "p1"), []step{
				{do: ended("a1"), want: []string{"end-lease a1 (done)", "pause p1 after a1"}},
				{do: requestKinds(pool{live: 1}, poolOnly, nil, "A"), want: []string{"claim A/pool id=2 pod=p2"}},
				{do: claimed(2, poolTask("a2", "A", "issue:1")), want: []string{"place a2 pod=p1", "resume p1", "closed claim=2 pod=p2"}},
				{do: info("p2"), want: []string{"warm"}},
			}),
		},
		{
			name:  "a pool claim is made against an idle pod with the budget full: it runs already",
			cfg:   budget(2),
			setup: setup(tenant("A", plain), warmPod("p1", "A"), warmPod("p2", "A")),
			steps: steps(runs(1, "p1", poolTask("a1", "A", ""), "p1"), []step{
				{do: ended("a1"), want: []string{"end-lease a1 (done)"}},
				{do: requestKinds(pool{live: 2}, poolOnly, nil, "A"), want: []string{"claim A/pool id=2 pod=p1"}},
			}),
		},
		{
			name:  "a task waiting for its key's held pod waits for room, then resumes it",
			cfg:   budget(1),
			setup: setup(tenant("A", plain), warmPod("p1", "A")),
			steps: steps(runs(1, "p1", poolTask("a1", "A", "issue:1"), "p1"), []step{
				{do: ended("a1"), want: []string{"end-lease a1 (done)", "pause p1 after a1"}},
				// The pool decides whether it has a pod to give.
				{do: requestKinds(pool{live: 1}, poolOnly, nil, "A"), want: []string{"acquire"}},
				{do: restoredTask(poolTask("a2", "A", "issue:1"))},
				{do: requestKinds(pool{live: 1, noCapacity: true}, poolOnly, nil, "A")},
				{do: requestKinds(pool{live: 0}, poolOnly, nil, "A"), want: []string{"place a2 pod=p1", "resume p1", "acquire"}},
			}),
		},
	})
}

func TestGuaranteesAndFairShare(t *testing.T) {
	run(t, []scenario{
		{
			name:  "a guarantee keeps a warm pod from others while its tenant has nothing to run",
			cfg:   budget(2),
			setup: setup(tenant("A", plain), tenant("B", policy.TenantSettings{Guarantee: 1}), warmPod("p1", "A", "B"), warmPod("p2", "A", "B")),
			steps: steps(runs(1, "p1", poolTask("a1", "A", ""), "p1"), []step{
				{do: requestKinds(pool{live: 2}, poolOnly, nil, "A")},
				{do: requestKinds(pool{live: 2}, poolOnly, nil, "B"), want: []string{"claim B/pool id=2 pod=p2"}},
			}),
		},
		{
			name:  "the tenant occupying fewer pods is claimed for first, though the other's task is older",
			setup: setup(tenant("A", plain), tenant("B", plain), warmPod("p1", "A", "B"), warmPod("p2", "A", "B")),
			steps: steps(runs(1, "p1", poolTask("a1", "A", ""), "p1"), []step{
				{do: pending("A", policy.KindPool, queued("a2", 0, time.Hour))},
				{do: pending("B", policy.KindPool, queued("b1", 0, 0))},
				{do: requestKinds(pool{live: 2}, poolOnly, nil, "A", "B"), want: []string{"claim B/pool id=2 pod=p2"}},
			}),
		},
		{
			name: "weights share the pods beyond the guarantees",
			setup: setup(tenant("A", policy.TenantSettings{Weight: 2}), tenant("B", plain),
				warmPod("p1", "A", "B"), warmPod("p2", "A", "B"), warmPod("p3", "A", "B")),
			steps: []step{
				{do: pending("A", policy.KindPool, queued("a1", 0, 0), queued("a2", 0, 0))},
				{do: pending("B", policy.KindPool, queued("b1", 0, time.Hour), queued("b2", 0, time.Hour))},
				// After the claim A would stand at 1/2, B at 1/1: A first, though
				// B's task is older.
				{do: requestKinds(pool{live: 3}, poolOnly, nil, "A", "B"), want: []string{"claim A/pool id=1 pod=p1"}},
				{do: claimed(1, poolTask("a1", "A", "")), want: []string{"place a1 pod=p1"}},
				// 2/2 against 1/1: a tie, and B's task is older.
				{do: requestKinds(pool{live: 3}, poolOnly, nil, "A", "B"), want: []string{"claim B/pool id=2 pod=p2"}},
				{do: claimed(2, poolTask("b1", "B", "")), want: []string{"place b1 pod=p2"}},
				{do: requestKinds(pool{live: 3}, poolOnly, nil, "A", "B"), want: []string{"claim A/pool id=3 pod=p3"}},
			},
		},
		{
			name:  "a quota counts running tasks, not held or idle pods",
			setup: setup(tenant("A", policy.TenantSettings{Quota: 1}), warmPod("p1", "A"), warmPod("p2", "A")),
			steps: steps(runs(1, "p1", poolTask("a1", "A", "issue:1"), "p1"), []step{
				{do: requestKinds(pool{live: 2}, cleanOnly, nil, "A")},
				{do: ended("a1"), want: []string{"end-lease a1 (done)", "pause p1 after a1"}},
				{do: requestKinds(pool{live: 2}, cleanOnly, nil, "A"), want: []string{"claim A/clean id=2 pod=p2"}},
			}),
		},
	})
}

func TestTenantsAndLosses(t *testing.T) {
	run(t, []scenario{
		{
			name:  "a removed tenant's held and idle pods are deleted, and its running pods when their task ends",
			setup: setup(tenant("A", plain), warmPod("p1", "A"), warmPod("p2", "A"), warmPod("p3", "A")),
			steps: steps(
				runs(1, "p1", poolTask("a1", "A", ""), "p1"),
				runs(2, "p2", poolTask("a2", "A", "issue:2"), "p2"),
				runs(3, "p3", poolTask("a3", "A", ""), "p3"),
				[]step{
					{do: ended("a1"), want: []string{"end-lease a1 (done)"}},
					{do: ended("a2"), want: []string{"end-lease a2 (done)", "pause p2 after a2"}},
					{do: removed("A"), want: []string{"delete p1 (tenant removed)", "delete p2 (tenant removed)"}},
					{do: ended("a3"), want: []string{"end-lease a3 (done)", "delete p3 after a3 (tenant removed)"}},
				}),
		},
		{
			name:  "a lost pod fails its started task",
			setup: setup(tenant("A", plain), warmPod("p1", "A")),
			steps: steps(runs(1, "p1", poolTask("a1", "A", ""), "p1"), []step{
				{do: lost("p1"), want: []string{"fail a1 (pod lost)", "end-lease a1 (lost)"}},
				{do: info("p1"), want: []string{"unknown"}},
			}),
		},
		{
			name:  "a task whose pod was lost before it started takes the next pod, or fails after the pod wait",
			setup: setup(tenant("A", plain), warmPod("p1", "A")),
			steps: []step{
				{do: requestKinds(pool{live: 1}, poolOnly, nil, "A"), want: []string{"claim A/pool id=1 pod=p1"}},
				{do: claimed(1, poolTask("a1", "A", "")), want: []string{"place a1 pod=p1"}},
				{do: lost("p1")},
				{do: requestKinds(pool{live: 0}, poolOnly, nil, "A"), want: []string{"acquire"}},
				{do: acquired("p2", "A"), want: []string{"place a1 pod=p2"}},
			},
		},
		{
			name:  "a waiting task fails after the pod wait",
			setup: setup(tenant("A", plain), warmPod("p1", "A")),
			steps: []step{
				{do: requestKinds(pool{live: 1}, poolOnly, nil, "A"), want: []string{"claim A/pool id=1 pod=p1"}},
				{do: claimed(1, poolTask("a1", "A", "")), want: []string{"place a1 pod=p1"}},
				{do: lost("p1")},
				{after: 3*time.Minute + time.Second, do: tick(), want: []string{"fail a1 (no pod could take the task in time)"}},
			},
		},
		{
			name:  "a claim whose pod was lost in flight places its task elsewhere",
			setup: setup(tenant("A", plain), warmPod("p1", "A"), warmPod("p2", "A")),
			steps: []step{
				{do: requestKinds(pool{live: 2}, poolOnly, nil, "A"), want: []string{"claim A/pool id=1 pod=p1"}},
				{do: lost("p1")},
				{do: claimed(1, poolTask("a1", "A", "")), want: []string{"place a1 pod=p2"}},
			},
		},
	})
}
