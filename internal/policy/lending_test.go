package policy_test

import (
	"fmt"
	"testing"

	"sandbox-manager/internal/policy"
)

// A guarantee lends its lent part (LendingLimit) while its tenant wants no
// pod, and keeps its reserved part (Guarantee - LendingLimit) always. A
// borrowed pod comes back when the borrower's task on it ends: nothing is
// preempted.

// targets lists each tenant's target from Shares.
func targets() func(*policy.Policy) []string {
	return func(p *policy.Policy) []string {
		var out []string
		for _, s := range p.Shares() {
			out = append(out, fmt.Sprintf("%s=%d", s.Tenant, s.Target))
		}
		return out
	}
}

func pendingUnknown(tenant string, kind policy.Kind) func(*policy.Policy) []string {
	return func(p *policy.Policy) []string { p.PendingUnknown(tenant, kind); return nil }
}

// claims is one claim for t against claimedOn, whose task goes there, with
// live pods running.
func claims(live int, res policy.ClaimID, claimedOn string, t policy.Task, tenants ...string) []step {
	return []step{
		{do: requestKinds(pool{live: live}, poolOnly, nil, tenants...), want: []string{fmt.Sprintf("claim %s/pool id=%d pod=%s", t.Tenant, res, claimedOn)}},
		{do: claimed(res, t), want: []string{"place " + t.ID + " pod=" + claimedOn}},
		{do: started(t.ID)},
	}
}

// borrowed leaves d (guarantee 2, lending limit 1) with nothing queued and b
// running b1 (key issue:1) on p1, b2 (no key) on p2 and b3 on p3, one of
// them in d's lent part; p4 is warm. Then d's tasks d1 and d2 arrive: d1
// takes p4, its reserved part, and d2 finds no pod.
func borrowed() []step {
	return steps(
		[]step{
			{do: pending("d", policy.KindPool)},
			{do: pending("b", policy.KindPool, queued("b1", 0, 0), queued("b2", 0, 0), queued("b3", 0, 0), queued("b4", 0, 0))},
		},
		claims(4, 1, "p1", poolTask("b1", "b", "issue:1"), "d", "b"),
		claims(4, 2, "p2", poolTask("b2", "b", ""), "d", "b"),
		claims(4, 3, "p3", poolTask("b3", "b", ""), "d", "b"),
		[]step{
			// d's reserved part stays kept.
			{do: requestKinds(pool{live: 4}, poolOnly, nil, "b")},
			{do: targets(), want: []string{"b=3", "d=1"}},
			{do: pending("d", policy.KindPool, queued("d1", 0, 0), queued("d2", 0, 0))},
			{do: targets(), want: []string{"b=2", "d=2"}},
		},
		claims(4, 4, "p4", poolTask("d1", "d", ""), "d", "b"),
		[]step{
			// d wants its whole guarantee: b may take no pod, and d's claim
			// finds no room while b's tasks run.
			{do: requestKinds(full(4), poolOnly, nil, "d", "b")},
			{do: requestKinds(full(4), poolOnly, nil, "b")},
		},
	)
}

func TestAGuaranteeLendsItsIdlePart(t *testing.T) {
	lender := policy.TenantSettings{Guarantee: 2, LendingLimit: 1}
	four := setup(tenant("d", lender), tenant("b", plain),
		warmPod("p1", "d", "b"), warmPod("p2", "d", "b"), warmPod("p3", "d", "b"), warmPod("p4", "d", "b"))
	run(t, []scenario{
		{
			name:  "an idle lender with a lending limit of 1 of 2 lends one pod, not two",
			cfg:   budget(4),
			setup: four,
			steps: steps(
				[]step{
					{do: pending("d", policy.KindPool)},
					{do: pending("b", policy.KindPool, queued("b1", 0, 0), queued("b2", 0, 0), queued("b3", 0, 0), queued("b4", 0, 0))},
				},
				claims(4, 1, "p1", poolTask("b1", "b", ""), "b"),
				claims(4, 2, "p2", poolTask("b2", "b", ""), "b"),
				claims(4, 3, "p3", poolTask("b3", "b", ""), "b"),
				[]step{{do: requestKinds(pool{live: 4}, poolOnly, nil, "b")}},
			),
		},
		{
			name:  "the lent pod comes back held: when the borrower's task ends, the lender asks for a pod at once",
			cfg:   budget(4),
			setup: four,
			steps: steps(borrowed(), []step{
				{do: ended("b1"), want: []string{"end-lease b1 (done)", "pause p1 after b1"}},
				{do: requestKinds(pool{live: 3}, poolOnly, nil, "d", "b"), want: []string{"acquire"}},
				{do: acquired("p5", "d", "b")},
				{do: requestKinds(pool{live: 4}, poolOnly, nil, "d", "b"), want: []string{"claim d/pool id=5 pod=p5"}},
			}),
		},
		{
			name:  "the lent pod comes back idle: the lender's claim deletes it for its room",
			cfg:   budget(4),
			setup: four,
			steps: steps(borrowed(), []step{
				{do: ended("b2"), want: []string{"end-lease b2 (done)"}},
				// b may not take its own idle pod back.
				{do: requestKinds(full(4), poolOnly, nil, "b")},
				{do: requestKinds(full(4), poolOnly, nil, "d", "b"), want: []string{"delete p2 (idle, its room taken for queued work)"}},
				{do: requestKinds(pool{live: 3}, poolOnly, nil, "d", "b"), want: []string{"acquire"}},
			}),
		},
		{
			name: "with no pending list read, or one that could not be read, the whole guarantee is kept",
			cfg:  budget(4),
			setup: setup(tenant("d", policy.TenantSettings{Guarantee: 2, LendingLimit: 2}), tenant("b", plain),
				warmPod("p1", "d", "b"), warmPod("p2", "d", "b"), warmPod("p3", "d", "b"), warmPod("p4", "d", "b")),
			steps: steps(
				[]step{{do: pending("b", policy.KindPool, queued("b1", 0, 0), queued("b2", 0, 0), queued("b3", 0, 0), queued("b4", 0, 0))}},
				claims(4, 1, "p1", poolTask("b1", "b", ""), "b"),
				claims(4, 2, "p2", poolTask("b2", "b", ""), "b"),
				[]step{
					{do: requestKinds(pool{live: 4}, poolOnly, nil, "b")},
					{do: pending("d", policy.KindPool)},
				},
				claims(4, 3, "p3", poolTask("b3", "b", ""), "b"),
				[]step{
					{do: pendingUnknown("d", policy.KindPool)},
					{do: requestKinds(pool{live: 4}, poolOnly, nil, "b")},
				},
			),
		},
		{
			name: "guarantees over the budget keep the reserved part before the lent part",
			cfg:  budget(4),
			// Scaled to the budget, d and e keep 2 each; d's reserved part is 1, e's 0.
			setup: setup(tenant("d", policy.TenantSettings{Guarantee: 4, LendingLimit: 3}), tenant("e", policy.TenantSettings{Guarantee: 4, LendingLimit: 4}), tenant("b", plain),
				warmPod("p1", "d", "e", "b"), warmPod("p2", "d", "e", "b"), warmPod("p3", "d", "e", "b"), warmPod("p4", "d", "e", "b")),
			steps: steps(
				[]step{
					{do: pending("d", policy.KindPool)},
					{do: pending("e", policy.KindPool)},
					{do: pending("b", policy.KindPool, queued("b1", 0, 0), queued("b2", 0, 0), queued("b3", 0, 0), queued("b4", 0, 0))},
				},
				claims(4, 1, "p1", poolTask("b1", "b", ""), "b"),
				claims(4, 2, "p2", poolTask("b2", "b", ""), "b"),
				claims(4, 3, "p3", poolTask("b3", "b", ""), "b"),
				[]step{{do: requestKinds(pool{live: 4}, poolOnly, nil, "b")}},
			),
		},
		{
			name: "a restored policy with borrowers running lends nothing until it reads the lender's list",
			cfg:  budget(4),
			setup: setup(tenant("d", policy.TenantSettings{Guarantee: 2, LendingLimit: 2}), tenant("b", plain),
				restored("p1", policy.PodInfo{Phase: policy.PhaseRunning, Tenant: "b", Kind: policy.KindPool, Task: "b1", Started: true}),
				restored("p2", policy.PodInfo{Phase: policy.PhaseRunning, Tenant: "b", Kind: policy.KindPool, Task: "b2", Started: true}),
				warmPod("p3", "d", "b"), warmPod("p4", "d", "b")),
			steps: []step{
				{do: pending("b", policy.KindPool, queued("b3", 0, 0))},
				{do: requestKinds(pool{live: 4}, poolOnly, nil, "b")},
				{do: pending("d", policy.KindPool)},
				{do: requestKinds(pool{live: 4}, poolOnly, nil, "b"), want: []string{"claim b/pool id=1 pod=p3"}},
			},
		},
	})
}

func TestALendingLimitOutsideTheGuaranteeIsRefused(t *testing.T) {
	p, err := policy.New(policy.Config{})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []policy.TenantSettings{{Guarantee: 2, LendingLimit: 3}, {Guarantee: 2, LendingLimit: -1}} {
		if err := p.SetTenant("d", s); err == nil {
			t.Errorf("SetTenant(%+v) = nil, want an error", s)
		}
	}
	if err := p.SetTenant("d", policy.TenantSettings{Guarantee: 2, LendingLimit: 2}); err != nil {
		t.Errorf("SetTenant with the whole guarantee lent: %v", err)
	}
}
