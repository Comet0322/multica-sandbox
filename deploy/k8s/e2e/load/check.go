package main

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
)

// Criterion is one line of the verdict: what was expected, what the run
// shows, and whether that passes. Hard criteria allow no exception.
type Criterion struct {
	Name     string `json:"name"`
	Hard     bool   `json:"hard"`
	Expected string `json:"expected"`
	Measured string `json:"measured"`
	Pass     bool   `json:"pass"`
	// Info is reported, not gated.
	Info bool `json:"info,omitempty"`
}

// Verdict is the checker's result.
type Verdict struct {
	Criteria []Criterion       `json:"criteria"`
	Waits    []WaitStats       `json:"waits"`
	Steps    []StepStats       `json:"steps,omitempty"`
	Knee     *Knee             `json:"knee,omitempty"`
	Ceiling  *Ceiling          `json:"ceiling,omitempty"`
	Entitled []EntitledSeries  `json:"-"`
	Notes    []string          `json:"notes,omitempty"`
	Pass     bool              `json:"pass"`
	Counts   map[string]int    `json:"counts"`
	Extra    map[string]string `json:"extra,omitempty"`
}

// EntitledSeries is the oracle's entitlement of one workspace at each good
// sample, for the report.
type EntitledSeries struct {
	WS string
	T  []float64
	E  []float64
}

// WaitStats are one workspace's waits, exact nearest-rank percentiles.
type WaitStats struct {
	WS       string  `json:"ws"`
	Tasks    int     `json:"tasks"`
	Claimed  int     `json:"claimed"`
	ClaimP50 float64 `json:"claim_p50"`
	ClaimP95 float64 `json:"claim_p95"`
	ClaimP99 float64 `json:"claim_p99"`
	ClaimMax float64 `json:"claim_max"`
	StartP50 float64 `json:"start_p50"`
	StartP95 float64 `json:"start_p95"`
	StartP99 float64 `json:"start_p99"`
	StartMax float64 `json:"start_max"`
}

// Percentile is the nearest-rank percentile q (0 to 100) of xs; NaN for
// none.
func Percentile(xs []float64, q float64) float64 {
	v := finite(xs)
	if len(v) == 0 {
		return math.NaN()
	}
	sort.Float64s(v)
	rank := int(math.Ceil(q / 100 * float64(len(v))))
	return v[min(max(rank, 1), len(v))-1]
}

func finite(xs []float64) []float64 {
	out := make([]float64, 0, len(xs))
	for _, x := range xs {
		if !math.IsNaN(x) && !math.IsInf(x, 0) {
			out = append(out, x)
		}
	}
	return out
}

func secs(x float64) string {
	switch {
	case math.IsNaN(x):
		return "n/a"
	case x >= 120:
		return fmt.Sprintf("%.1f min", x/60)
	default:
		return fmt.Sprintf("%.1f s", x)
	}
}

// Check judges the history.
func Check(h *History) Verdict {
	v := Verdict{Counts: map[string]int{}, Extra: map[string]string{}}
	add := func(c Criterion) { v.Criteria = append(v.Criteria, c) }
	p := h.P

	// --- hard rules --------------------------------------------------------
	add(checkLag(h))
	add(Criterion{Name: "drained", Hard: true, Expected: "every task ended within " + p.Drain.D().String() + " of the last arrival",
		Measured: map[bool]string{true: "drained", false: h.Run.DrainNote}[h.Run.Drained], Pass: h.Run.Drained})
	add(checkBudget(h))
	add(checkQuota(h))
	add(checkGuaranteeKept(h))
	add(checkExactlyOnce(h, &v))
	add(checkNotStopped(h))

	// --- bounds -------------------------------------------------------------
	if p.Manager.FailoverAt != nil {
		add(checkFailover(h))
	}
	ent := entitlements(h)
	v.Entitled = ent.series
	if p.Checks.Share != nil {
		add(checkShare(h, ent))
	}
	add(checkJain(h, ent))
	add(checkTargetAgrees(h, ent))
	if b := p.Checks.Starvation; b != nil {
		add(checkStarvation(h, ent, b.Bound.S()))
	}
	if b := p.Checks.GuaranteeWait; b != nil {
		add(checkGuaranteeWait(h, b.Bound.S(), false))
	}
	if b := p.Checks.LentWait; b != nil {
		add(checkGuaranteeWait(h, b.Bound.S(), true))
	}
	v.Waits = waitStats(h)
	if w := p.Checks.Waits; w != nil {
		add(checkWaits(h, v.Waits, w))
	}
	if o := p.Checks.Order; o != nil {
		addMany(&v, checkOrder(h, o))
	}
	if pr := p.Checks.Priority; pr != nil {
		add(checkPriority(h, pr.MaxInversions))
	}
	add(checkHolds(h))
	if p.Steps != nil {
		v.Steps, v.Knee, v.Ceiling = stepStats(h)
		addMany(&v, kneeCriteria(h, v.Steps, v.Knee, v.Ceiling))
	}
	v.Pass = true
	for _, c := range v.Criteria {
		if !c.Info && !c.Pass {
			v.Pass = false
		}
	}
	return v
}

// addMany appends several criteria.
func addMany(v *Verdict, cs []Criterion) { v.Criteria = append(v.Criteria, cs...) }

func checkLag(h *History) Criterion {
	var worst float64
	errs := 0
	for _, a := range h.Arrivals {
		worst = max(worst, a.Lag)
		if a.Err != "" {
			errs++
		}
	}
	c := Criterion{Name: "open-loop arrivals", Hard: true,
		Expected: fmt.Sprintf("all %d arrivals sent, none later than %s", len(Schedule(h.P)), h.P.MaxLag.D()),
		Measured: fmt.Sprintf("%d sent, %d refused, latest %.2f s late", len(h.Arrivals), errs, worst)}
	c.Pass = errs == 0 && worst <= h.P.MaxLag.S() && len(h.Arrivals) == len(Schedule(h.P))
	return c
}

func checkBudget(h *History) Criterion {
	worst, over := 0, 0
	for _, s := range h.Samples {
		if s.OK {
			worst = max(worst, s.Live)
			if s.Live > h.P.Pods.Budget {
				over++
			}
		}
	}
	m := fmt.Sprintf("at most %d live pods in the inventory (%d samples over)", worst, over)
	if h.Sim != nil {
		simMax := 0
		for _, e := range h.Sim {
			if e.Ev == "create" {
				simMax = max(simMax, e.Live)
			}
		}
		m += fmt.Sprintf("; at most %d simulated pods at once", simMax)
		if simMax > h.P.Pods.Budget {
			over++
		}
	}
	return Criterion{Name: "budget never exceeded", Hard: true, Expected: fmt.Sprintf("<= %d pods", h.P.Pods.Budget), Measured: m, Pass: over == 0}
}

// concurrency is the most intervals open at once.
func concurrency(iv [][2]float64) int {
	type edge struct {
		t float64
		d int
	}
	var es []edge
	for _, x := range iv {
		es = append(es, edge{x[0], 1}, edge{x[1], -1})
	}
	sort.Slice(es, func(i, j int) bool { return es[i].t < es[j].t || es[i].t == es[j].t && es[i].d < es[j].d })
	n, top := 0, 0
	for _, e := range es {
		n += e.d
		top = max(top, n)
	}
	return top
}

// claimedIntervals are each claimed task's [claimed, ended) by workspace;
// a task that never ended is open until the end.
func claimedIntervals(h *History) map[string][][2]float64 {
	end := h.Run.End - h.Run.T0
	out := map[string][][2]float64{}
	for _, t := range h.Tasks {
		if math.IsNaN(t.Claimed) {
			continue
		}
		e := t.RecEnded
		if math.IsNaN(e) {
			e = end
		}
		out[t.WS] = append(out[t.WS], [2]float64{t.Claimed, e})
	}
	return out
}

func checkQuota(h *History) Criterion {
	iv := claimedIntervals(h)
	var parts []string
	pass, any := true, false
	for _, w := range h.WS {
		q := h.P.QuotaOf(w)
		if q == 0 {
			continue
		}
		any = true
		top := concurrency(iv[w.Name])
		sampled := 0
		for _, s := range h.Samples {
			sampled = max(sampled, s.WS[w.Name].Run)
		}
		parts = append(parts, fmt.Sprintf("%s: %d claimed at once (record), %d running (samples), quota %d", w.Name, top, sampled, q))
		if top > q || sampled > q {
			pass = false
		}
	}
	if !any {
		return Criterion{Name: "quota never exceeded", Hard: true, Expected: "no workspace has a quota", Measured: "n/a", Pass: true, Info: true}
	}
	return Criterion{Name: "quota never exceeded", Hard: true, Expected: "claimed tasks at once <= quota", Measured: strings.Join(parts, "; "), Pass: pass}
}

// checkGuaranteeKept: no workspace takes the pods kept for another's
// reserved part, so at every sample the pods occupied plus every unmet
// reserved part (scaled to the live pods, as documented) fit in the budget.
// With no lending limit, the reserved part is the whole guarantee.
func checkGuaranteeKept(h *History) Criterion {
	const name = "a reserved part never taken"
	anyG := false
	for _, w := range h.WS {
		anyG = anyG || w.Guarantee > 0
	}
	if !anyG {
		return Criterion{Name: name, Hard: true, Expected: "no workspace has a guarantee", Measured: "n/a", Pass: true, Info: true}
	}
	bad, n := 0, 0
	worst := 0.0
	var first string
	for _, s := range h.Samples {
		if !s.OK || len(s.WS) == 0 {
			continue
		}
		n++
		r := Reserved(s.Live, h.demands(&s))
		var used float64
		for name, ws := range s.WS {
			used += math.Max(float64(ws.Occ), math.Floor(r[name]))
		}
		worst = max(worst, used)
		if used > float64(h.P.Pods.Budget)+1e-9 {
			bad++
			if first == "" {
				first = fmt.Sprintf(" (first at %s)", secs(s.T))
			}
		}
	}
	return Criterion{Name: name, Hard: true,
		Expected: fmt.Sprintf("occupied pods plus unmet reserved parts <= %d at every sample", h.P.Pods.Budget),
		Measured: fmt.Sprintf("at most %.0f; %d of %d samples over%s", worst, bad, n, first), Pass: bad == 0}
}

func checkExactlyOnce(h *History, v *Verdict) Criterion {
	issues, follows, sentErr := 0, 0, 0
	for _, a := range h.Arrivals {
		switch {
		case a.Err != "":
			sentErr++
		case a.FollowUp == 0:
			issues++
		default:
			follows++
		}
	}
	tasksOf := map[string]int{}
	var problems []string
	note := func(format string, args ...any) {
		if len(problems) < 6 {
			problems = append(problems, fmt.Sprintf(format, args...))
		}
	}
	completed, simFailed, bad, cutOff := 0, 0, 0, 0
	for _, t := range h.Tasks {
		tasksOf[t.Issue]++
		w, _ := h.workspace(t.WS)
		// A run whose drain ran out stops with tasks still queued or
		// running; the drained rule fails for them. They are cut off, not
		// lost, as long as no pod started one twice.
		if !h.Run.Drained && (t.Status == "queued" || t.Status == "dispatched" || t.Status == "running") &&
			(!t.InRecord || t.RecState != "ended") && t.Execs <= 1 {
			cutOff++
			continue
		}
		switch {
		case t.Status == "completed":
			completed++
		case t.Status == "failed" && w.FailRate > 0 && strings.Contains(t.Error, "simulated failure"):
			simFailed++
		default:
			bad++
			note("task %s ended %s (%s)", short(t.ID), t.Status, t.Error)
		}
		if !t.InRecord {
			bad++
			note("task %s is not in the dispatch record", short(t.ID))
		} else if t.RecState != "ended" {
			bad++
			note("task %s is %s in the record", short(t.ID), t.RecState)
		}
		if t.Execs >= 0 && t.Execs != 1 && (t.Status == "completed" || t.Status == "failed") {
			bad++
			note("task %s ran %d times on the simulated pods", short(t.ID), t.Execs)
		}
		if t.Attempt > 1 {
			v.Counts["retried"]++
		}
	}
	for id := range h.Issues {
		if tasksOf[id] == 0 {
			bad++
			note("issue %s has no task", short(id))
		}
	}
	if h.P.Mode == "real" {
		for id, is := range h.Issues {
			done := 0
			for _, t := range h.Tasks {
				if t.Issue == id && t.Status == "completed" {
					done++
				}
			}
			if is.Comments != done {
				bad++
				note("issue %s: %d agent runs commented, %d tasks completed", short(id), is.Comments, done)
			}
		}
	}
	for _, id := range h.RecordOnly {
		bad++
		note("the record holds task %s, which Multica did not report", short(id))
	}
	v.Counts["issues"], v.Counts["follow_ups"], v.Counts["tasks"] = issues, follows, len(h.Tasks)
	v.Counts["completed"], v.Counts["failed_simulated"] = completed, simFailed
	v.Counts["coalesced"] = issues + follows - len(h.Tasks)
	v.Counts["cut_off"] = cutOff
	m := fmt.Sprintf("%d issues and %d follow-ups made %d tasks (%d follow-ups folded into a queued task); %d completed, %d failed as simulated, %d problems",
		issues, follows, len(h.Tasks), issues+follows-len(h.Tasks), completed, simFailed, bad)
	if cutOff > 0 {
		m += fmt.Sprintf("; %d still queued or running when the drain ran out (not judged)", cutOff)
	}
	if len(problems) > 0 {
		m += ": " + strings.Join(problems, "; ")
	}
	return Criterion{Name: "every task ended exactly once", Hard: true,
		Expected: "each issue has a task; each task ended once in Multica and in the record, run by one pod once", Measured: m,
		Pass: bad == 0 && sentErr == 0 && len(h.Tasks) > 0}
}

func short(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// checkNotStopped: every lease ended with its pod's report or Multica's
// word that the task ended, none because a pod was lost or let go.
func checkNotStopped(h *History) Criterion {
	reasons := map[string]int{}
	bad := 0
	for _, t := range h.Tasks {
		if !t.InRecord || !h.Run.Drained && t.RecState != "ended" {
			continue // cut off by the drain, still running
		}
		reasons[t.EndReason]++
		r := t.EndReason
		if !(strings.HasPrefix(r, "pod reported ") || strings.HasPrefix(r, "upstream task ended: completed") || strings.HasPrefix(r, "upstream task ended: failed")) {
			bad++
		}
	}
	var parts []string
	for r, n := range reasons {
		parts = append(parts, fmt.Sprintf("%q x%d", r, n))
	}
	sort.Strings(parts)
	return Criterion{Name: "no running task stopped", Hard: true, Expected: "every lease ends by its pod's report or Multica's end",
		Measured: strings.Join(parts, ", "), Pass: bad == 0}
}

func checkFailover(h *History) Criterion {
	bound := h.P.Checks.FailoverGap
	var kills, gaps []string
	pass := true
	for _, e := range h.Events {
		switch e.Ev {
		case "kill":
			kills = append(kills, fmt.Sprintf("%s killed at %s", e.Replica, secs(e.T)))
		case "leading":
			gaps = append(gaps, fmt.Sprintf("%s led %.1f s later", e.Replica, e.GapS))
			if bound != nil && e.GapS > bound.S() {
				pass = false
			}
		}
	}
	if len(kills) == 0 || len(gaps) == 0 {
		pass = false
	}
	exp := "the follower leads after the leader is killed"
	if bound != nil {
		exp += " within " + bound.D().String()
	}
	return Criterion{Name: "failover", Expected: exp, Measured: strings.Join(append(kills, gaps...), "; "), Pass: pass}
}

type entitlement struct {
	series []EntitledSeries
	// at holds, per good sample index, each workspace's entitlement.
	at map[int]map[string]float64
}

func entitlements(h *History) entitlement {
	out := entitlement{at: map[int]map[string]float64{}}
	idx := map[string]int{}
	for i, s := range h.Samples {
		if !s.OK || len(s.WS) == 0 {
			continue
		}
		e := Entitle(h.P.Pods.Budget, h.demands(&h.Samples[i]))
		out.at[i] = e
		for name, x := range e {
			j, ok := idx[name]
			if !ok {
				j = len(out.series)
				idx[name] = j
				out.series = append(out.series, EntitledSeries{WS: name})
			}
			out.series[j].T = append(out.series[j].T, s.T)
			out.series[j].E = append(out.series[j].E, x)
		}
	}
	return out
}

// inShareWindow reports whether t is in one of the share check's phases,
// past the settle time from the phase's start.
func inShareWindow(p *Profile, t float64) bool {
	sc := p.Checks.Share
	for _, ph := range p.Phases {
		if slices.Contains(sc.Phases, ph.Name) && t >= ph.From.S()+sc.Settle.S() && t < ph.Until.S() {
			return true
		}
	}
	return false
}

func checkShare(h *History, ent entitlement) Criterion {
	sc := h.P.Checks.Share
	type acc struct {
		n, within int
		sum       float64
	}
	per := map[string]*acc{}
	for i, s := range h.Samples {
		e, ok := ent.at[i]
		if !ok || !inShareWindow(h.P, s.T) {
			continue
		}
		for name, ws := range s.WS {
			if ws.Queued == 0 {
				continue
			}
			a := per[name]
			if a == nil {
				a = &acc{}
				per[name] = a
			}
			d := float64(ws.Occ) - e[name]
			a.n++
			a.sum += d
			if math.Abs(d) <= sc.Within+1e-9 {
				a.within++
			}
		}
	}
	names := make([]string, 0, len(per))
	for n := range per {
		names = append(names, n)
	}
	sort.Strings(names)
	pass := len(names) > 0
	var parts []string
	for _, n := range names {
		a := per[n]
		frac, mean := float64(a.within)/float64(a.n), a.sum/float64(a.n)
		ok := frac >= sc.Fraction && math.Abs(mean) <= sc.MeanWithin
		if a.n < 10 {
			ok = true // too few backlogged samples to judge
		}
		pass = pass && ok
		parts = append(parts, fmt.Sprintf("%s %.0f%% within, mean %+.2f (%d samples)%s", n, 100*frac, mean, a.n, map[bool]string{true: "", false: " FAIL"}[ok]))
	}
	if len(names) == 0 {
		parts = append(parts, "no backlogged workspace in the window")
	}
	return Criterion{Name: "weighted share",
		Expected: fmt.Sprintf("each backlogged workspace within %.0f pod of the calculator in >= %.0f%% of samples, mean within %.1f (phases %s, after %s)",
			sc.Within, 100*sc.Fraction, sc.MeanWithin, strings.Join(sc.Phases, ", "), sc.Settle.D()),
		Measured: strings.Join(parts, "; "), Pass: pass}
}

func checkJain(h *History, ent entitlement) Criterion {
	var js []float64
	for i, s := range h.Samples {
		e, ok := ent.at[i]
		if !ok || (h.P.Checks.Share != nil && !inShareWindow(h.P, s.T)) {
			continue
		}
		var xs []float64
		for name, ws := range s.WS {
			if ws.Queued > 0 && e[name] > 0 {
				xs = append(xs, float64(ws.Occ)/e[name])
			}
		}
		if len(xs) >= 2 {
			js = append(js, Jain(xs))
		}
	}
	m := "no sample with two backlogged workspaces"
	if len(js) > 0 {
		m = fmt.Sprintf("mean %.3f, p5 %.3f over %d samples", mean(js), Percentile(js, 5), len(js))
	}
	return Criterion{Name: "Jain's index (occupied / entitled)", Expected: "reported, not gated", Measured: m, Pass: true, Info: true}
}

func mean(xs []float64) float64 {
	v := finite(xs)
	if len(v) == 0 {
		return math.NaN()
	}
	var s float64
	for _, x := range v {
		s += x
	}
	return s / float64(len(v))
}

// checkTargetAgrees reports how often the manager's own target_pods and the
// calculator differ by more than a pod.
func checkTargetAgrees(h *History, ent entitlement) Criterion {
	n, off := 0, 0
	for i, s := range h.Samples {
		e, ok := ent.at[i]
		if !ok {
			continue
		}
		for name, ws := range s.WS {
			if ws.Queued == 0 {
				continue
			}
			n++
			if math.Abs(float64(ws.Target)-e[name]) > 1+1e-9 {
				off++
			}
		}
	}
	m := "no backlogged samples"
	if n > 0 {
		m = fmt.Sprintf("%.1f%% of %d backlogged workspace-samples differ by more than one pod", 100*float64(off)/float64(n), n)
	}
	return Criterion{Name: "manager's target_pods vs calculator", Expected: "reported, not gated", Measured: m, Pass: true, Info: true}
}

// checkStarvation: whenever a workspace has work waiting and occupies at
// least a pod less than its entitlement, its next claim comes within the
// bound.
func checkStarvation(h *History, ent entitlement, bound float64) Criterion {
	claims := map[string][]float64{}
	for _, t := range h.Tasks {
		if !math.IsNaN(t.Claimed) {
			claims[t.WS] = append(claims[t.WS], t.Claimed)
		}
	}
	for _, c := range claims {
		sort.Float64s(c)
	}
	end := h.Run.End - h.Run.T0
	worst, worstWS, worstAt := 0.0, "", 0.0
	for i, s := range h.Samples {
		e, ok := ent.at[i]
		if !ok {
			continue
		}
		for name, ws := range s.WS {
			if ws.Queued == 0 || float64(ws.Occ) > e[name]-1+1e-9 {
				continue
			}
			c := claims[name]
			j := sort.SearchFloat64s(c, s.T)
			next := end
			if j < len(c) {
				next = c[j]
			}
			if d := next - s.T; d > worst {
				worst, worstWS, worstAt = d, name, s.T
			}
		}
	}
	m := "no workspace was ever a pod under its entitlement with work waiting"
	if worstWS != "" {
		m = fmt.Sprintf("longest %s (%s, under its entitlement at %s)", secs(worst), worstWS, secs(worstAt))
	}
	return Criterion{Name: "no starvation below entitlement", Expected: "next claim within " + secs(bound), Measured: m, Pass: worst <= bound}
}

// checkGuaranteeWait: a task queued while its workspace, with the tasks
// queued before it, is below its reserved part is claimed within the bound
// (guarantee_wait). With lent set, it judges the tasks beyond the reserved
// part but inside the guarantee instead (lent_wait): their pods may be
// borrowed, and come back as the borrowers' tasks end.
func checkGuaranteeWait(h *History, bound float64, lent bool) Criterion {
	worst, n, over := 0.0, 0, 0
	for _, w := range h.WS {
		if w.Guarantee == 0 {
			continue
		}
		var mine []*TaskRec
		for _, t := range h.Tasks {
			if t.WS == w.Name {
				mine = append(mine, t)
			}
		}
		// Multica's created_at has whole seconds, so a burst ties: between
		// equals, the order of their claims stands for the order of arrival.
		sort.SliceStable(mine, func(i, j int) bool {
			a, b := mine[i], mine[j]
			return a.Created < b.Created || a.Created == b.Created && (a.Claimed < b.Claimed || math.IsNaN(b.Claimed) && !math.IsNaN(a.Claimed))
		})
		for i, t := range mine {
			s := h.sampleAt(t.Created)
			if s == nil {
				continue
			}
			ds := h.demands(s)
			g, r := Guarantees(h.P.Pods.Budget, ds)[w.Name], Reserved(h.P.Pods.Budget, ds)[w.Name]
			ahead := 0
			for _, o := range mine[:i] {
				if !(o.Claimed <= t.Created) {
					ahead++
				}
			}
			at := float64(s.WS[w.Name].Occ + ahead)
			if inReserved := at < math.Floor(r); inReserved == lent || at >= math.Floor(g) {
				continue
			}
			n++
			d := t.WaitClaim()
			if math.IsNaN(d) {
				d = math.Inf(1)
			}
			worst = max(worst, d)
			if d > bound {
				over++
			}
		}
	}
	c := Criterion{Name: "a guaranteed workspace gets its pods", Expected: fmt.Sprintf("a task within its workspace's reserved part claimed within %s", secs(bound)),
		Measured: fmt.Sprintf("%d such tasks, longest %s, %d over", n, secs(worst), over), Pass: over == 0}
	if lent {
		c.Name, c.Expected = "a lender gets its lent pods back", fmt.Sprintf("a task beyond its workspace's reserved part, within its guarantee, claimed within %s", secs(bound))
	}
	return c
}

func waitStats(h *History) []WaitStats {
	var out []WaitStats
	for _, w := range h.WS {
		var claim, start []float64
		n := 0
		for _, t := range h.Tasks {
			if t.WS != w.Name {
				continue
			}
			n++
			claim = append(claim, t.WaitClaim())
			start = append(start, t.WaitStart())
		}
		if n == 0 {
			continue
		}
		out = append(out, WaitStats{WS: w.Name, Tasks: n, Claimed: len(finite(claim)),
			ClaimP50: Percentile(claim, 50), ClaimP95: Percentile(claim, 95), ClaimP99: Percentile(claim, 99), ClaimMax: Percentile(claim, 100),
			StartP50: Percentile(start, 50), StartP95: Percentile(start, 95), StartP99: Percentile(start, 99), StartMax: Percentile(start, 100)})
	}
	return out
}

func checkWaits(h *History, ws []WaitStats, wc *WaitCheck) Criterion {
	pass := true
	var parts []string
	for _, s := range ws {
		mx, p95 := wc.Max.S(), wc.P95.S()
		if o, ok := wc.PerWorkspace[s.WS]; ok {
			if o.Max > 0 {
				mx = o.Max.S()
			}
			if o.P95 > 0 {
				p95 = o.P95.S()
			}
		}
		ok := (mx == 0 || s.ClaimMax <= mx) && (p95 == 0 || s.ClaimP95 <= p95) && s.Claimed == s.Tasks
		pass = pass && ok
		parts = append(parts, fmt.Sprintf("%s p95 %s max %s (bounds %s, %s)%s", s.WS, secs(s.ClaimP95), secs(s.ClaimMax), secs(p95), secs(mx),
			map[bool]string{true: "", false: " FAIL"}[ok]))
	}
	return Criterion{Name: "no workspace starves (waits)", Expected: "queued-to-claimed p95 and max within each workspace's bounds",
		Measured: strings.Join(parts, "; "), Pass: pass}
}

// checkOrder replays every claim against the documented pick rule, from the
// dispatch record (exact while holds are off: a workspace occupies the pods
// of its claimed tasks): the workspace claimed for has the fewest pods beyond
// its guarantee per unit of weight among those with a task waiting and room
// under their quota, and between equals the one whose task waited longest.
// A task counts as waiting a second after Multica queued it, the time the
// next tick takes to read it.
func checkOrder(h *History, oc *OrderCheck) []Criterion {
	claimed := make([]*TaskRec, 0, len(h.Tasks))
	for _, t := range h.Tasks {
		if !math.IsNaN(t.Claimed) {
			claimed = append(claimed, t)
		}
	}
	sort.Slice(claimed, func(i, j int) bool { return claimed[i].Claimed < claimed[j].Claimed })
	picks, okPicks, ties, okTies := 0, 0, 0, 0
	for _, x := range claimed {
		c := x.Claimed
		type cand struct {
			key, oldest float64
		}
		cands := map[string]cand{}
		for _, w := range h.WS {
			occ := 0
			oldest := math.Inf(1)
			for _, t := range h.Tasks {
				if t.WS != w.Name {
					continue
				}
				if t != x && t.Claimed < c && !(t.RecEnded <= c) {
					occ++
				}
				waiting := t.Created <= c-1 && !(t.Claimed < c)
				if t == x || waiting {
					oldest = math.Min(oldest, t.Created)
				}
			}
			if math.IsInf(oldest, 1) {
				continue
			}
			if q := h.P.QuotaOf(w); q > 0 && occ >= q {
				continue
			}
			cands[w.Name] = cand{key: math.Max(0, float64(occ-w.Guarantee)) / float64(w.Weight), oldest: oldest}
		}
		best := math.Inf(1)
		for _, cd := range cands {
			best = math.Min(best, cd.key)
		}
		var mins []string
		for name, cd := range cands {
			if cd.key <= best+1e-9 {
				mins = append(mins, name)
			}
		}
		picks++
		if slices.Contains(mins, x.WS) {
			okPicks++
		}
		if len(mins) >= 2 {
			ties++
			first := math.Inf(1)
			for _, n := range mins {
				first = math.Min(first, cands[n].oldest)
			}
			if cands[x.WS].oldest <= first+1 {
				okTies++
			}
		}
	}
	frac := func(a, b int) float64 {
		if b == 0 {
			return 1
		}
		return float64(a) / float64(b)
	}
	out := []Criterion{{Name: "pick rule at each claim", Expected: fmt.Sprintf(">= %.0f%% of claims go to a workspace with the fewest pods beyond its guarantee per weight", 100*oc.Fraction),
		Measured: fmt.Sprintf("%.1f%% of %d claims", 100*frac(okPicks, picks), picks), Pass: frac(okPicks, picks) >= oc.Fraction}}
	if oc.TiesFraction > 0 {
		out = append(out, Criterion{Name: "ties go to the longest wait", Expected: fmt.Sprintf(">= %.0f%% of tied claims go to the longest-waiting task", 100*oc.TiesFraction),
			Measured: fmt.Sprintf("%.1f%% of %d ties", 100*frac(okTies, ties), ties), Pass: ties > 0 && frac(okTies, ties) >= oc.TiesFraction})
	}
	return out
}

// checkPriority counts the claims made while a task of the same workspace
// with a higher priority had waited a second or more.
func checkPriority(h *History, maxInv float64) Criterion {
	rank := func(p string) int { return slices.Index(priorities, p) }
	claims, inv := 0, 0
	for _, x := range h.Tasks {
		if math.IsNaN(x.Claimed) {
			continue
		}
		claims++
		for _, y := range h.Tasks {
			if y.WS == x.WS && rank(y.Priority) > rank(x.Priority) && y.Created <= x.Claimed-1 && !(y.Claimed <= x.Claimed) {
				inv++
				break
			}
		}
	}
	f := 0.0
	if claims > 0 {
		f = float64(inv) / float64(claims)
	}
	return Criterion{Name: "priority within a workspace", Expected: fmt.Sprintf("<= %.0f%% of claims made while a higher-priority task of the workspace waited", 100*maxInv),
		Measured: fmt.Sprintf("%d of %d claims (%.1f%%)", inv, claims, 100*f), Pass: f <= maxInv}
}

// checkHolds reports how many follow-ups queued within their issue's hold
// ran on the issue's previous pod.
func checkHolds(h *History) Criterion {
	byKey := map[string][]*TaskRec{}
	for _, t := range h.Tasks {
		if t.InRecord && t.Key != "" {
			byKey[t.WS+"/"+t.Key] = append(byKey[t.WS+"/"+t.Key], t)
		}
	}
	eligible, hits := 0, 0
	for _, ts := range byKey {
		sort.Slice(ts, func(i, j int) bool { return ts[i].Claimed < ts[j].Claimed })
		for i := 1; i < len(ts); i++ {
			prev, next := ts[i-1], ts[i]
			w, _ := h.workspace(next.WS)
			gap := next.Created - prev.RecEnded
			if math.IsNaN(gap) || gap < 0 || gap > h.P.HoldOf(w) {
				continue
			}
			eligible++
			if next.Pod != "" && next.Pod == prev.Pod {
				hits++
			}
		}
	}
	c := Criterion{Name: "hold hit rate", Expected: "reported", Info: true, Pass: true}
	if hc := h.P.Checks.HoldHits; hc != nil {
		c.Expected, c.Info = fmt.Sprintf(">= %.0f%% of follow-ups within their hold on the held pod", 100*hc.Min), false
		c.Pass = eligible > 0 && float64(hits) >= hc.Min*float64(eligible)
	}
	c.Measured = fmt.Sprintf("%d of %d follow-ups queued within their hold ran on the held pod", hits, eligible)
	if eligible > 0 {
		c.Measured += fmt.Sprintf(" (%.0f%%)", 100*float64(hits)/float64(eligible))
	}
	return c
}
