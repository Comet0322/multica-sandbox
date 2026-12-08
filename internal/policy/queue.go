package policy

import (
	"cmp"
	"slices"
	"time"
)

// StatusQueued is the status of a pending task nobody has claimed yet.
const StatusQueued = "queued"

// Pending is a task on a pending list, as the server lists it.
type Pending struct {
	ID        string
	Priority  int
	CreatedAt time.Time
	// Status is the server's task status. The list also holds tasks already
	// handed to a claimer ("dispatched"); only StatusQueued ones are ordered.
	Status string
}

// pendingList is the last pending list read for a target.
type pendingList struct {
	// queued are the list's queued tasks not yet claimed here.
	queued []Pending
	// probed is set once a claim was sent that no queued task accounted for,
	// or a claim returned nothing. No such claim is sent again until the next
	// list: the claim lets the server promote deferred retries and reclaim
	// stale dispatches, which never show as queued, so it is worth one try per
	// list and no more.
	probed bool
}

// PendingChanged records the pending list of a tenant's runtimes of one
// kind, read on a dispatch tick. It replaces the previous one.
func (p *Policy) PendingChanged(tenant string, kind Kind, tasks []Pending) {
	l := &pendingList{}
	for _, t := range tasks {
		if t.Status == StatusQueued {
			l.queued = append(l.queued, t)
		}
	}
	p.pending[Target{tenant, kind}] = l
	delete(p.unread, Target{tenant, kind})
}

// PendingUnknown forgets a pending list that could not be read. The target
// is then claimed for in turn, as if no lists were read at all, and its
// tenant lends nothing until its list is read again.
func (p *Policy) PendingUnknown(tenant string, kind Kind) {
	delete(p.pending, Target{tenant, kind})
	p.unread[Target{tenant, kind}] = true
}

// claimOrder lists the targets to try for a claim, best first. The targets
// with a queued task come first, in fair order (see fairOrder); tasks that
// claims in flight will take are left out. Then come, in turn after the
// target claimed for last, the targets still worth one claim without a
// queued task: those whose pending list is unknown, and those not yet probed
// since their last list.
func (p *Policy) claimOrder(req ClaimRequest) []Target {
	inFlight := map[Target]int{}
	for _, r := range p.inFlight {
		inFlight[r.target]++
	}
	var targets []Target
	for _, t := range req.Tenants {
		for _, k := range req.Kinds {
			targets = append(targets, Target{t, k})
		}
	}
	heads := map[Target]Pending{}
	for _, tg := range targets {
		l := p.pending[tg]
		if l == nil {
			continue
		}
		if rest := l.queued[min(inFlight[tg], len(l.queued)):]; len(rest) > 0 {
			heads[tg] = head(rest)
		}
	}
	order := p.fairOrder(heads)
	n := len(targets)
	start := 0
	if i := slices.Index(targets, p.lastTarget); i >= 0 {
		start = i + 1
	}
	for i := 0; i < n; i++ {
		tg := targets[(start+i)%n]
		if l := p.pending[tg]; (l == nil || !l.probed) && !slices.Contains(order, tg) {
			order = append(order, tg)
		}
	}
	return order
}

func comparePending(a, b Pending) int {
	if c := cmp.Compare(b.Priority, a.Priority); c != 0 {
		return c
	}
	if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
		return c
	}
	return cmp.Compare(a.ID, b.ID)
}

// head is the task the server hands out first from a pending list: the
// highest priority, then the oldest.
func head(tasks []Pending) Pending { return slices.MinFunc(tasks, comparePending) }

// claimable reports whether a claim may be sent for a target now: its
// tenant is served, not excluded from this round, not backing off, and one
// more task fits in its quota.
func (p *Policy) claimable(tg Target, req ClaimRequest) bool {
	s, served := p.tenants[tg.Tenant]
	if !served || slices.Contains(req.Exclude, tg) || p.cfg.Now().Before(p.backoff[tg.Tenant]) {
		return false
	}
	return s.Quota == 0 || p.running(tg.Tenant)+1 <= s.Quota
}

// claimSent records a claim sent for a target: when no queued task of its
// pending list accounts for it, it is the one claim allowed per list.
func (p *Policy) claimSent(tg Target) {
	l := p.pending[tg]
	if l == nil {
		return
	}
	n := 0
	for _, r := range p.inFlight {
		if r.target == tg {
			n++
		}
	}
	if n > len(l.queued) {
		l.probed = true
	}
}

// claimAnswered updates a target's pending list with a claim's outcome: a
// returned task is no longer queued, and an empty claim means nothing more is
// claimable there until the next list.
func (p *Policy) claimAnswered(tg Target, t *Task, failed bool) {
	l := p.pending[tg]
	if l == nil || failed {
		return
	}
	if t == nil {
		l.queued, l.probed = nil, true
		return
	}
	l.queued = slices.DeleteFunc(l.queued, func(q Pending) bool { return q.ID == t.ID })
}

// ClaimRequest asks for a claim, with what the caller knows of the pods the
// policy does not hold.
type ClaimRequest struct {
	// Tenants are the tenants that may be claimed from, in rotation order
	// for claims no queued task orders.
	Tenants []string
	// Kinds are the runtime kinds claimed for.
	Kinds []Kind
	// Exclude are targets already tried in this round.
	Exclude []Target
	// NoCapacity says the pool has no ready pod to give this round.
	NoCapacity bool
	// LivePods counts every pod that runs: warm, starting, running and
	// idle, not the paused (held) ones nor the lost ones. With
	// Config.MaxPods it tells whether the budget is full; without it the
	// guarantees are scaled to it.
	LivePods int
	// Starting counts the pods on their way to ready. Each will take a
	// queued task, so no idle pod is deleted for the work they cover.
	Starting int
}

// RequestClaim picks the target to claim for and sets aside a pod any task
// of it can run on: an idle pod of the tenant for the pool kind, else a warm
// pod. It returns at most one Claim. Nothing is claimed while tasks still
// wait for a pod: the policy asks for one with Acquire, or, when the pool
// has none to give, deletes an idle pod for the oldest (see makeRoom). When
// the first target that may claim has no such pod, the policy asks for one
// with Acquire; when the budget is full, it deletes an idle pod for a target
// with a queued task that the pods starting do not cover (see roomFor).
// Otherwise the task stays queued upstream until a pod is ready or a running
// task ends.
func (p *Policy) RequestClaim(req ClaimRequest) []Decision {
	p.livePods = req.LivePods
	p.trimStarting()
	ds := p.placeWaiting()
	if len(p.waiting) > 0 {
		if !req.NoCapacity {
			return append(ds, Acquire{})
		}
		if d := p.makeRoom(p.waiting[0].Tenant, req); d != nil {
			ds = append(ds, d)
		}
		return ds
	}
	for _, tg := range p.claimOrder(req) {
		if !p.claimable(tg, req) {
			continue
		}
		// A tenant takes its own idle pod only as it may a warm one: either
		// way it occupies one more pod.
		take := p.mayTakePod(tg.Tenant)
		var pd *podState
		if take && tg.Kind == KindPool {
			pd = p.idlePod(tg.Tenant, nil)
		}
		if pd == nil && take {
			pd = p.warmPod(tg.Tenant, nil)
		}
		// With the budget full, a lingering pod takes the claim: a task of
		// its key runs on it; any other waits, and the pod is paused for it.
		if pd == nil && take && p.full(req) {
			pd = p.lingeringPod(tg)
		}
		if pd == nil {
			if !take {
				continue
			}
			if d := p.roomFor(tg, req); d != nil {
				return append(ds, d)
			}
			if !req.NoCapacity {
				return append(ds, Acquire{})
			}
			continue
		}
		p.nextClaim++
		r := &claimInFlight{id: p.nextClaim, pod: pd, target: tg}
		p.inFlight[r.id] = r
		pd.claim = r
		p.lastTarget = tg
		p.claimSent(tg)
		return append(ds, Claim{Tenant: tg.Tenant, Kind: tg.Kind, ID: r.id, Pod: pd.id})
	}
	return ds
}

// roomFor deletes an idle pod to make room for a target that may take a
// pod and has none: when the target has a queued task no claim in flight
// accounts for, and makeRoom finds the room is to be made. Nil when nothing
// is to go.
func (p *Policy) roomFor(tg Target, req ClaimRequest) Decision {
	if p.probing(tg) || p.pending[tg] == nil {
		return nil
	}
	return p.makeRoom(tg.Tenant, req)
}

// makeRoom pauses a lingering pod, or else deletes an idle pod, for a
// tenant's work: when the budget is
// full, the pods starting do not cover the work in sight, and each of them
// was started in room made for a tenant (a pod starting for no one reaches
// the work, first in order, sooner than a pod started now). The idle pod
// goes of a tenant with nothing queued first, then of the tenant that stands
// highest (fair order's last), then the one idle longest. The lingering
// pod paused is the one whose linger ends first. The pod that
// starts in its room counts for the tenant. Nil when nothing is to go.
func (p *Policy) makeRoom(tenant string, req ClaimRequest) Decision {
	if !p.full(req) || req.Starting > len(p.startingFor) || req.Starting >= p.Wanted(req.Tenants, req.Kinds) {
		return nil
	}
	var linger *podState
	for _, pd := range p.sortedPods() {
		if pd.phase == PhaseLinger && pd.claim == nil && (linger == nil || pd.until.Before(linger.until)) {
			linger = pd
		}
	}
	if linger != nil {
		p.startingFor = append(p.startingFor, tenant)
		return p.hold(linger, p.cfg.Now(), "")
	}
	g := p.guarantees()
	goesFirst := func(a, b *podState) bool {
		aq, bq := len(p.Queued(a.tenant)) > 0, len(p.Queued(b.tenant)) > 0
		if aq != bq {
			return !aq
		}
		if a.tenant != b.tenant {
			if c := compareShares(p.shareOf(a.tenant, g), p.shareOf(b.tenant, g)); c != 0 {
				return c > 0
			}
		}
		return a.since.Before(b.since)
	}
	var best *podState
	for _, pd := range p.sortedPods() {
		if pd.phase == PhaseIdle && pd.claim == nil && (best == nil || goesFirst(pd, best)) {
			best = pd
		}
	}
	if best == nil {
		return nil
	}
	d := p.delete(best, Delete{Pod: best.id, Reason: reasonRoom})
	p.startingFor = append(p.startingFor, tenant)
	return d
}

// full reports whether the budget has no room for another pod: by the
// policy's count, or the pool's when it keeps the budget.
func (p *Policy) full(req ClaimRequest) bool {
	if p.cfg.MaxPods == 0 {
		return req.NoCapacity
	}
	return !p.room()
}

// lingeringPod is a lingering pod of the target no claim was made against,
// the one whose linger ends first.
func (p *Policy) lingeringPod(tg Target) *podState {
	var best *podState
	for _, pd := range p.sortedPods() {
		if pd.phase == PhaseLinger && pd.tenant == tg.Tenant && pd.kind == tg.Kind && pd.claim == nil && (best == nil || pd.until.Before(best.until)) {
			best = pd
		}
	}
	return best
}

// trimStarting forgets the oldest starts made for a tenant beyond the room
// the policy's own running pods leave in the budget: that room went to a
// paused pod's resume, or its pod never came.
func (p *Policy) trimStarting() {
	room := p.budget()
	for _, pd := range p.pods {
		if !pd.phase.Paused() {
			room--
		}
	}
	if n := len(p.startingFor) - max(room, 0); n > 0 {
		p.startingFor = p.startingFor[n:]
	}
}

// probing reports whether a claim for the target would be a probe: its
// pending list was read and has no queued task left that claims in flight
// do not account for.
func (p *Policy) probing(tg Target) bool {
	l := p.pending[tg]
	if l == nil {
		return false
	}
	inFlight := 0
	for _, r := range p.inFlight {
		if r.target == tg {
			inFlight++
		}
	}
	return len(l.queued) <= inFlight
}

// ClaimReturned records a claim's outcome: the task it returned, nil when it
// returned none, with failed set when the upstream call failed. The task
// goes where placeFor says; the pod the claim was made against is free again and keeps
// its phase when the task goes elsewhere.
func (p *Policy) ClaimReturned(id ClaimID, t *Task, failed bool) []Decision {
	r := p.inFlight[id]
	if r == nil {
		// The pod the claim was made against went away while it was in flight.
		if t == nil {
			return nil
		}
		ts := &taskState{Task: *t}
		if pd, giveWay := p.placeFor(ts, nil); pd != nil {
			return p.put(pd, giveWay, ts)
		}
		p.wait(ts)
		return nil
	}
	delete(p.inFlight, id)
	r.pod.claim = nil
	if failed {
		p.backoff[r.target.Tenant] = p.cfg.Now().Add(p.cfg.Backoff)
	} else {
		delete(p.backoff, r.target.Tenant)
	}
	p.claimAnswered(r.target, t, failed)
	closed := ClaimClosed{Claim: id, Pod: r.pod.id}
	if t == nil {
		return []Decision{closed}
	}
	ts := &taskState{Task: *t}
	pd, giveWay := p.placeFor(ts, r.pod)
	if pd == nil {
		p.wait(ts)
		return []Decision{closed}
	}
	ds := p.put(pd, giveWay, ts)
	if pd == r.pod || giveWay == r.pod {
		return ds
	}
	return append(ds, closed)
}

// Wanted is how many more ready pods the work in sight could take now: the
// tasks waiting for a pod, and each served tenant's queued tasks that no
// claim in flight accounts for, within its quota's room, less its idle pods
// for its pool tasks and the warm pods no claim was made against. A queued
// task of a key with a held pod resumes that pod instead, which the pending
// list does not tell, so this may ask for more than is used.
func (p *Policy) Wanted(tenants []string, kinds []Kind) int {
	inFlight := map[Target]int{}
	for _, r := range p.inFlight {
		inFlight[r.target]++
	}
	n := len(p.waiting)
	for _, t := range tenants {
		s, served := p.tenants[t]
		if !served || p.cfg.Now().Before(p.backoff[t]) {
			continue
		}
		queued := 0
		for _, k := range kinds {
			if l := p.pending[Target{t, k}]; l != nil {
				n := max(len(l.queued)-inFlight[Target{t, k}], 0)
				if k == KindPool {
					n = max(n-p.idlePods(t), 0)
				}
				queued += n
			}
		}
		if s.Quota > 0 {
			queued = min(queued, max(s.Quota-p.running(t), 0))
		}
		n += queued
	}
	for _, pd := range p.pods {
		if pd.phase == PhaseWarm && pd.claim == nil {
			n--
		}
	}
	return max(n, 0)
}

// idlePods counts a tenant's idle pods no claim was made against.
func (p *Policy) idlePods(tenant string) int {
	n := 0
	for _, pd := range p.pods {
		if pd.phase == PhaseIdle && pd.tenant == tenant && pd.claim == nil {
			n++
		}
	}
	return n
}

// Queued lists a tenant's queued tasks not claimed yet, of every kind, in
// the order the server would hand them out: priority, then age.
func (p *Policy) Queued(tenant string) []Pending {
	var out []Pending
	for tg, l := range p.pending {
		if tg.Tenant == tenant {
			out = append(out, l.queued...)
		}
	}
	slices.SortFunc(out, comparePending)
	return out
}

// running counts what a tenant's quota counts: its tasks, placed, running
// or waiting for a pod, and its claims in flight.
func (p *Policy) running(tenant string) int {
	n := 0
	for _, ts := range p.tasks {
		if ts.Tenant == tenant {
			n++
		}
	}
	for _, r := range p.inFlight {
		if r.target.Tenant == tenant {
			n++
		}
	}
	return n
}
