package policy

import (
	"cmp"
	"slices"
)

// Fair sharing between tenants. A pod never serves another tenant, so
// tenants share the pods in whole pods: a tenant occupies its running pods
// and the pods its claims in flight were made against. Its held pods are
// paused and run no pod; its idle pods run. Neither occupies anything.
//
// Each tenant has a guarantee and a weight (TenantSettings):
//
//   - The guarantee is kept for it. While the tenant occupies fewer pods
//     than its guarantee, the rest is kept from other tenants. The
//     guarantees are scaled down in proportion when they add up to more
//     than the budget.
//   - Its lending limit is the part of the guarantee other tenants may
//     borrow while the tenant wants no pod (see wants). The rest, the
//     reserved part, is kept even while it has nothing to run; scaling takes
//     the lent part first. A borrowed pod is the borrower's running pod:
//     once the lender wants pods again, no other tenant takes a pod from its
//     room, and the pod comes back when the borrower's task on it ends.
//     Nothing is marked as lent: it is all counted at each decision.
//   - The weight shares out the pods beyond the guarantees: the next claim
//     goes to the tenant that would stand lowest beyond its guarantee per
//     unit of weight once it took the pod (the D'Hondt rule, weighted
//     water-filling in whole pods). Priority and age order tasks within one
//     tenant only.
//
// A pod starting in the room an idle pod left for a tenant (roomFor) counts
// toward that tenant's standing until a pod is acquired, so fair order does
// not make room for the same tenant again while its pod starts.
//
// Running tasks are never preempted, and nothing else needs to go: a full
// budget waits for a running task to end.

// weightOf is a tenant's weight; zero counts as one.
func weightOf(s TenantSettings) int { return max(s.Weight, 1) }

// occupiedBy reports whether a pod counts toward a tenant's occupancy.
func occupiedBy(pd *podState, tenant string) bool {
	if pd.phase == PhaseRunning {
		return pd.tenant == tenant
	}
	return pd.claim != nil && pd.claim.target.Tenant == tenant
}

// occupied reports whether a pod counts toward some tenant's occupancy.
func occupied(pd *podState) bool { return pd.phase == PhaseRunning || pd.claim != nil }

// occupiedPods counts the pods a tenant occupies.
func (p *Policy) occupiedPods(tenant string) int {
	n := 0
	for _, pd := range p.pods {
		if occupiedBy(pd, tenant) {
			n++
		}
	}
	return n
}

// budget is the number of pods the guarantees are scaled to: the budget,
// or the live pods when the pool keeps the budget.
func (p *Policy) budget() int {
	if p.cfg.MaxPods > 0 {
		return p.cfg.MaxPods
	}
	return p.livePods
}

// guarantees are the guarantees in effect: as configured when they fit,
// else each scaled down in proportion (rounded down).
func (p *Policy) guarantees() map[string]int {
	out := map[string]int{}
	sum := 0
	for id, s := range p.tenants {
		out[id] = s.Guarantee
		sum += s.Guarantee
	}
	budget := p.budget()
	if sum <= budget {
		return out
	}
	for id, g := range out {
		out[id] = g * budget / sum
	}
	return out
}

// wants reports whether a tenant wants pods, or may: it has a queued task
// that no claim in flight accounts for, a task waiting for a pod, or a
// pending list not read (none yet, or the last read failed). Unknown counts
// as wanting, so a policy lends nothing until it has read the lists.
func (p *Policy) wants(tenant string) bool {
	for _, ts := range p.waiting {
		if ts.Tenant == tenant {
			return true
		}
	}
	read := false
	for tg := range p.pending {
		if tg.Tenant != tenant {
			continue
		}
		read = true
		if !p.probing(tg) {
			return true
		}
	}
	for tg := range p.unread {
		if tg.Tenant == tenant {
			return true
		}
	}
	return !read
}

// keeps is the room kept for each tenant: its guarantee in effect while it
// wants pods, else its reserved part, min(Guarantee - LendingLimit, g).
func (p *Policy) keeps(g map[string]int) map[string]int {
	out := map[string]int{}
	for id, s := range p.tenants {
		if p.wants(id) {
			out[id] = g[id]
		} else {
			out[id] = min(s.Guarantee-s.LendingLimit, g[id])
		}
	}
	return out
}

// share is a tenant's standing for fair sharing: its occupancy, with the
// pods starting in the room made for it, beyond its guarantee, and its
// weight.
type share struct {
	excess, weight int
}

func (p *Policy) shareOf(tenant string, guarantees map[string]int) share {
	starting := 0
	for _, t := range p.startingFor {
		if t == tenant {
			starting++
		}
	}
	return share{excess: p.occupiedPods(tenant) + starting - guarantees[tenant], weight: weightOf(p.tenants[tenant])}
}

// compareShares orders a before b when a would have less excess per unit of
// weight than b after one more pod. Compared before the pod, a tenant of
// weight 2 ties with one of weight 1 at half its excess.
func compareShares(a, b share) int {
	return cmp.Compare((a.excess+1)*b.weight, (b.excess+1)*a.weight)
}

// mayTakePod reports whether a tenant may take one more pod that nobody
// occupies: it is under its guarantee, or the pods nobody occupies still
// cover what is kept for the other tenants (keeps) afterwards.
func (p *Policy) mayTakePod(tenant string) bool {
	g := p.guarantees()
	if p.occupiedPods(tenant) < g[tenant] {
		return true
	}
	keep := p.keeps(g)
	kept, taken := 0, 0
	for id := range p.tenants {
		if id != tenant {
			kept += max(keep[id]-p.occupiedPods(id), 0)
		}
	}
	if kept == 0 {
		return true
	}
	for _, pd := range p.pods {
		if occupied(pd) {
			taken++
		}
	}
	return p.budget()-taken-1 >= kept
}

// fairOrder orders the targets with a queued task: the tenant with the least
// excess per unit of weight after the claim first, then the one whose next
// task has waited longest.
func (p *Policy) fairOrder(heads map[Target]Pending) []Target {
	g := p.guarantees()
	order := make([]Target, 0, len(heads))
	for tg := range heads {
		order = append(order, tg)
	}
	slices.SortFunc(order, func(a, b Target) int {
		if a.Tenant != b.Tenant {
			if c := compareShares(p.shareOf(a.Tenant, g), p.shareOf(b.Tenant, g)); c != 0 {
				return c
			}
		}
		if c := heads[a].CreatedAt.Compare(heads[b].CreatedAt); c != 0 {
			return c
		}
		return cmp.Or(cmp.Compare(a.Tenant, b.Tenant), cmp.Compare(a.Kind, b.Kind))
	})
	return order
}

// ShareInfo is a tenant's fair share, for the inventory.
type ShareInfo struct {
	Tenant string
	// Guarantee and Weight are as configured; GuaranteeInEffect is the
	// guarantee scaled to the budget.
	Guarantee, GuaranteeInEffect, Weight int
	// Occupied are the pods the tenant occupies; Holding its held pods,
	// paused, and Idle its idle pods, running, which occupy nothing.
	Occupied, Holding, Idle int
	// Target is the number of pods the tenant would occupy if every tenant
	// with work were given its share (see Shares).
	Target int
	// Queued counts the tasks on its pending lists not claimed yet.
	Queued int
}

// Shares reports every served tenant's fair share. The target splits the
// budget as the policy aims to: each tenant first gets the room kept for it
// (its guarantee in effect, or its reserved part while it wants no pod), and
// the rest goes by weight, one pod at a time, to the tenants that have work
// (a task queued or a pod occupied), never past what that work can use: its
// occupied pods plus its queued tasks.
func (p *Policy) Shares() []ShareInfo {
	g := p.guarantees()
	keep := p.keeps(g)
	out := make([]ShareInfo, 0, len(p.tenants))
	target := map[string]int{}
	demand := map[string]int{}
	left := p.budget()
	for id, s := range p.tenants {
		info := ShareInfo{Tenant: id, Guarantee: s.Guarantee, GuaranteeInEffect: g[id], Weight: weightOf(s), Occupied: p.occupiedPods(id)}
		for _, pd := range p.pods {
			if pd.tenant == id && (pd.phase == PhaseHeld || pd.phase == PhaseLinger) {
				info.Holding++
			}
			if pd.tenant == id && pd.phase == PhaseIdle {
				info.Idle++
			}
		}
		info.Queued = len(p.Queued(id))
		demand[id] = info.Occupied + info.Queued
		target[id] = keep[id]
		left -= keep[id]
		out = append(out, info)
	}
	for left > 0 {
		best := ""
		for id := range p.tenants {
			if target[id] >= demand[id] {
				continue
			}
			if best == "" {
				best = id
				continue
			}
			a := share{excess: target[id] - g[id], weight: weightOf(p.tenants[id])}
			b := share{excess: target[best] - g[best], weight: weightOf(p.tenants[best])}
			if c := compareShares(a, b); c < 0 || (c == 0 && id < best) {
				best = id
			}
		}
		if best == "" {
			break
		}
		target[best]++
		left--
	}
	for i := range out {
		out[i].Target = target[out[i].Tenant]
	}
	slices.SortFunc(out, func(a, b ShareInfo) int { return cmp.Compare(a.Tenant, b.Tenant) })
	return out
}

// LivePods is the number of live pods the policy last heard of (see
// ClaimRequest.LivePods).
func (p *Policy) LivePods() int { return p.livePods }
