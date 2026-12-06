package main

import (
	"bytes"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

func TestEntitleSharesByWeightAmongTheBacklogged(t *testing.T) {
	e := Entitle(8, []Demand{
		{Name: "a", Weight: 1, Occupied: 1, Queued: 10},
		{Name: "b", Weight: 1, Occupied: 1, Queued: 10},
		{Name: "c", Weight: 2, Occupied: 2, Queued: 10},
		{Name: "d", Weight: 4, Occupied: 4, Queued: 10},
	})
	for name, want := range map[string]float64{"a": 1, "b": 1, "c": 2, "d": 4} {
		if !near(e[name], want) {
			t.Errorf("%s: %v, want %v", name, e[name], want)
		}
	}
}

func TestEntitleKeepsAnIdleGuaranteeAndCapsByQuotaAndDemand(t *testing.T) {
	e := Entitle(10, []Demand{
		{Name: "idle", Guarantee: 2, Weight: 1},                   // nothing to do: its 2 stay kept
		{Name: "q", Weight: 1, Quota: 2, Occupied: 2, Queued: 30}, // capped at 2
		{Name: "small", Weight: 1, Occupied: 0, Queued: 1},        // wants 1 only
		{Name: "big", Weight: 1, Occupied: 3, Queued: 50},         // takes the rest
		{Name: "done", Weight: 1, Occupied: 2, Running: 1},        // keeps its running pod, not its idle one
	})
	want := map[string]float64{"idle": 2, "q": 2, "small": 1, "big": 4, "done": 1}
	for name, w := range want {
		if !near(e[name], w) {
			t.Errorf("%s: %v, want %v (all: %v)", name, e[name], w, e)
		}
	}
}

func TestEntitleScalesGuaranteesThatDoNotFit(t *testing.T) {
	g := Guarantees(4, []Demand{{Name: "a", Guarantee: 4}, {Name: "b", Guarantee: 4}})
	if !near(g["a"], 2) || !near(g["b"], 2) {
		t.Fatalf("guarantees %v, want 2 each", g)
	}
}

func TestEntitleLendsAnIdleGuaranteesLentPart(t *testing.T) {
	e := Entitle(10, []Demand{
		{Name: "lender", Guarantee: 2, LendingLimit: 1, Weight: 1},              // idle: keeps its reserved 1
		{Name: "running", Guarantee: 2, LendingLimit: 2, Weight: 1, Running: 1}, // idle: keeps its running pod
		{Name: "wants", Guarantee: 2, LendingLimit: 2, Weight: 1, Queued: 1},    // queued: its whole guarantee
		{Name: "big", Weight: 1, Occupied: 4, Queued: 50},                       // takes the rest
	})
	want := map[string]float64{"lender": 1, "running": 1, "wants": 2, "big": 6}
	for name, w := range want {
		if !near(e[name], w) {
			t.Errorf("%s: %v, want %v (all: %v)", name, e[name], w, e)
		}
	}
}

func TestReservedPartsScaleTheLentPartFirst(t *testing.T) {
	r := Reserved(4, []Demand{{Name: "a", Guarantee: 4, LendingLimit: 3}, {Name: "b", Guarantee: 4, LendingLimit: 4}, {Name: "c", Guarantee: 4}})
	g := Guarantees(4, []Demand{{Name: "a", Guarantee: 4}, {Name: "b", Guarantee: 4}, {Name: "c", Guarantee: 4}})
	if !near(r["a"], 1) || !near(r["b"], 0) || !near(r["c"], g["c"]) {
		t.Fatalf("reserved %v, want a 1, b 0, c its guarantee in effect %v", r, g["c"])
	}
}

func TestJain(t *testing.T) {
	if j := Jain([]float64{1, 1, 1, 1}); !near(j, 1) {
		t.Errorf("equal: %v", j)
	}
	// One pod off with four tenants at 2.5 each: 3, 3, 2, 2.
	if j := Jain([]float64{1.2, 1.2, 0.8, 0.8}); math.Abs(j-0.9615) > 1e-3 {
		t.Errorf("3,3,2,2 of 2.5: %v, want about 0.96", j)
	}
}

func TestPercentileIsNearestRank(t *testing.T) {
	xs := []float64{5, 1, 4, 2, 3, math.NaN()}
	for q, want := range map[float64]float64{50: 3, 95: 5, 100: 5, 0: 1} {
		if got := Percentile(xs, q); got != want {
			t.Errorf("p%v = %v, want %v", q, got, want)
		}
	}
}

func TestEveryProfileLoads(t *testing.T) {
	paths, _ := filepath.Glob("profiles/*.yaml")
	if len(paths) < 10 {
		t.Fatalf("found %d profiles", len(paths))
	}
	for _, path := range paths {
		p, err := LoadProfile(path)
		if err != nil {
			t.Error(err)
			continue
		}
		if len(Schedule(p)) == 0 {
			t.Errorf("%s: no arrivals", path)
		}
		if !strings.Contains(Plan(p), "expected ceiling") {
			t.Errorf("%s: the plan has no ceiling", path)
		}
	}
}

func TestProfileRefusesUnknownFieldsAndBadShapes(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"unknown.yaml":   "name: x\npods: {budget: 2}\nworkspaces: [{name: a, task: {fixed: 1s}}]\nnonsense: 1\n",
		"twodists.yaml":  "name: x\npods: {budget: 2}\nworkspaces: [{name: a, task: {fixed: 1s, exponential: 2s}}]\n",
		"badphase.yaml":  "name: x\npods: {budget: 2}\nworkspaces: [{name: a, task: {fixed: 1s}}]\nchecks: {share: {phases: [nope]}}\n",
		"failover1.yaml": "name: x\npods: {budget: 2}\nmanager: {replicas: 1, failover_at: 1m}\nworkspaces: [{name: a, task: {fixed: 1s}}]\n",
		"overlent.yaml":  "name: x\npods: {budget: 2}\nworkspaces: [{name: a, guarantee: 1, lending_limit: 2, task: {fixed: 1s}}]\n",
		"nolentwait.yaml": "name: x\npods: {budget: 2}\nworkspaces: [{name: a, guarantee: 1, lending_limit: 1, task: {fixed: 1s}}]\n" +
			"checks: {guarantee_wait: {bound: 10s}}\n",
	} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadProfile(path); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestScheduleIsSeededAndOpenLoop(t *testing.T) {
	p, err := LoadProfile("profiles/contention.yaml")
	if err != nil {
		t.Fatal(err)
	}
	a, b := Schedule(p), Schedule(p)
	if len(a) != len(b) {
		t.Fatal("two schedules of one seed differ in length")
	}
	for i := range a {
		if a[i] != b[i] {
			t.Fatalf("arrival %d differs: %+v vs %+v", i, a[i], b[i])
		}
	}
	// a's Poisson process: 8 a minute for 10 minutes, about 80 issues.
	n := 0
	for _, x := range a {
		if x.WS == "a" {
			n++
		}
	}
	if n < 55 || n > 105 {
		t.Errorf("a has %d issues, want about 80", n)
	}
	p.Seed++
	if c := Schedule(p); len(c) == len(a) && c[0] == a[0] {
		t.Error("another seed gave the same schedule")
	}
}

func TestCopiesJoinByStepAndShareTheRate(t *testing.T) {
	p, err := LoadProfile("profiles/ramp-workspaces.yaml")
	if err != nil {
		t.Fatal(err)
	}
	joins := map[int]int{}
	for _, w := range p.Expanded() {
		joins[w.JoinStep]++
	}
	if joins[-1] != 4 || joins[1] != 4 || joins[2] != 8 || joins[3] != 16 {
		t.Fatalf("joins by step %v, want 4 at the start, then 4, 8, 16", joins)
	}
	for _, a := range Schedule(p) {
		w, _ := (&History{WS: p.Expanded()}).workspace(a.WS)
		if w.JoinStep >= 0 && a.At < p.StepStart(w.JoinStep) {
			t.Fatalf("%s gets an arrival at %.0f s, before its step", a.WS, a.At)
		}
	}
}

// synthetic builds a history of two equal workspaces on two pods, each task
// claimed a second after it is queued and run for 10 s: a run that should
// pass every check.
func synthetic(t *testing.T) *History {
	t.Helper()
	p := &Profile{Name: "synthetic", Mode: "simulated", Pods: PodsSpec{Budget: 2, Warm: 1}, Manager: ManagerSpec{Replicas: 2},
		Sample: Duration(time.Second), Drain: Duration(time.Minute), MaxLag: Duration(time.Second),
		Workspaces: []WorkspaceSpec{
			{Name: "a", Weight: 1, Task: Dist{Fixed: ptr(Duration(10 * time.Second))}, Arrivals: []ArrivalSpec{{Burst: &Burst{At: 0, Count: 3, Spread: Duration(30 * time.Second)}}}},
			{Name: "b", Weight: 1, Task: Dist{Fixed: ptr(Duration(10 * time.Second))}, Arrivals: []ArrivalSpec{{Burst: &Burst{At: 0, Count: 3, Spread: Duration(30 * time.Second)}}}},
		},
		Phases: []Phase{{Name: "all", From: 0, Until: Duration(40 * time.Second)}},
		Checks: Checks{Share: &ShareCheck{Phases: []string{"all"}, Within: 1, Fraction: 0.95, MeanWithin: 0.5}}}
	p.defaults()
	h := &History{P: p, WS: p.Expanded(), Issues: map[string]IssueLog{}, Sim: []SimEvent{},
		Run: RunInfo{T0: 1000, End: 1060, Drained: true}}
	for _, a := range Schedule(p) {
		h.Arrivals = append(h.Arrivals, ArrivalLog{Arrival: a, ID: a.WS + string(rune('0'+a.Issue))})
	}
	for i, a := range h.Arrivals {
		id := "t" + a.ID
		h.Issues[a.ID] = IssueLog{ID: a.ID, WS: a.WS, Priority: "none"}
		c := a.At
		h.Tasks = append(h.Tasks, &TaskRec{ID: id, Issue: a.ID, WS: a.WS, Status: "completed", Priority: "none",
			Created: c, Claimed: c + 1, Handed: c + 1.5, Started: c + 2, RecEnded: c + 12, Ended: c + 12,
			InRecord: true, RecState: "ended", EndReason: "pod reported complete", Pod: "p" + string(rune('0'+i%2)), Key: a.ID, Execs: 1})
		h.Sim = append(h.Sim, SimEvent{T: c + 2, Ev: "start", Task: id})
	}
	for s := 0.0; s < 60; s++ {
		smp := Sample{T: s, OK: true, Max: 2, Live: 2, WS: map[string]WSample{}}
		for _, w := range []string{"a", "b"} {
			ws := WSample{}
			for _, tk := range h.Tasks {
				if tk.WS == w && tk.Claimed <= s && s < tk.RecEnded {
					ws.Occ++
					ws.Run++
				}
				if tk.WS == w && tk.Created <= s && s < tk.Claimed {
					ws.Queued++
				}
			}
			ws.Target = ws.Occ
			smp.WS[w] = ws
		}
		h.Samples = append(h.Samples, smp)
	}
	return h
}

func ptr[T any](v T) *T { return &v }

func TestCheckPassesAGoodHistory(t *testing.T) {
	v := Check(synthetic(t))
	for _, c := range v.Criteria {
		if !c.Pass && !c.Info {
			t.Errorf("%s failed: %s", c.Name, c.Measured)
		}
	}
	if !v.Pass {
		t.Error("verdict FAIL on a good history")
	}
}

func TestCheckCatchesBrokenRules(t *testing.T) {
	cases := map[string]func(h *History){
		"budget never exceeded":         func(h *History) { h.Samples[5].Live = 3 },
		"every task ended exactly once": func(h *History) { h.Tasks[0].Execs = 2 },
		"no running task stopped":       func(h *History) { h.Tasks[1].EndReason = "pod lost" },
		"open-loop arrivals":            func(h *History) { h.Arrivals[2].Lag = 3 },
		"drained":                       func(h *History) { h.Run.Drained = false },
		"quota never exceeded": func(h *History) {
			h.WS[0].Quota = 1
			h.Tasks[2].Claimed = h.Tasks[0].Claimed // a's first and second overlap
		},
	}
	for name, breakIt := range cases {
		h := synthetic(t)
		breakIt(h)
		v := Check(h)
		found := false
		for _, c := range v.Criteria {
			if c.Name == name {
				found = true
				if c.Pass {
					t.Errorf("%s passed after breaking it: %s", name, c.Measured)
				}
			}
		}
		if !found || v.Pass {
			t.Errorf("%s: found %v, verdict pass %v", name, found, v.Pass)
		}
	}
}

func TestShareCheckSeesAWorkspaceKeptOff(t *testing.T) {
	h := synthetic(t)
	// b occupies nothing while it has work waiting: the calculator gives it
	// a pod, so b is a pod off in every sample.
	for i := range h.Samples {
		ws := h.Samples[i].WS["b"]
		ws.Occ, ws.Queued = 0, 3
		h.Samples[i].WS["b"] = ws
		wa := h.Samples[i].WS["a"]
		wa.Occ, wa.Queued = 2, 3
		h.Samples[i].WS["a"] = wa
	}
	h.P.Checks.Share.Within = 0.5
	for _, c := range Check(h).Criteria {
		if c.Name == "weighted share" && c.Pass {
			t.Fatalf("share passed: %s", c.Measured)
		}
	}
}

func TestReportIsSelfContained(t *testing.T) {
	h := synthetic(t)
	v := Check(h)
	var b bytes.Buffer
	if err := Report(h, v, &b); err != nil {
		t.Fatal(err)
	}
	page := b.String()
	for _, want := range []string{"<svg", "Criteria", "budget never exceeded", "Pods occupied per workspace", "prefers-color-scheme:dark", "data-chart="} {
		if !strings.Contains(page, want) {
			t.Errorf("the report lacks %q", want)
		}
	}
	for _, banned := range []string{"http://", "https://", "<script src", "<link"} {
		if strings.Contains(page, banned) {
			t.Errorf("the report reaches the network: %q", banned)
		}
	}
}

func TestStepsFindTheKnee(t *testing.T) {
	p := &Profile{Steps: &StepsSpec{Every: Duration(time.Minute), Count: 3}, Checks: Checks{Knee: &KneeCheck{Completion: 0.95, WaitFactor: 2, LittleTolerance: 0.1}}}
	steps := []StepStats{
		{K: 1, Offered: 0.5, Completed: 0.5, WaitP95: 1, LittleOK: true},
		{K: 2, Offered: 1, Completed: 0.98, WaitP95: 1.5, LittleOK: true},
		{K: 3, Offered: 1.5, Completed: 1.0, WaitP95: 30, QueueRise: 40, LittleOK: true},
	}
	k := findKnee(p, steps)
	if k == nil || k.Step != 3 {
		t.Fatalf("knee %+v, want step 3", k)
	}
	steps[2].LittleOK = false
	if k := findKnee(p, steps); k != nil {
		t.Fatalf("a step failing Little's law counted: %+v", k)
	}
}

// criterion finds a criterion of a verdict by name.
func criterion(t *testing.T, v Verdict, name string) Criterion {
	t.Helper()
	for _, c := range v.Criteria {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("no criterion %q in %+v", name, v.Criteria)
	return Criterion{}
}

// a lends its guarantee of 1 while it has nothing queued, and b runs on
// both pods: the reserved part (none) is not taken. Without the lending
// limit, b took a's guarantee.
func TestAReservedPartIsNeverTakenButALentPartMayBe(t *testing.T) {
	borrowed := func(lending int) *History {
		h := synthetic(t)
		h.WS[0].Guarantee, h.WS[0].LendingLimit = 1, lending
		for i := range h.Samples {
			h.Samples[i].WS["a"] = WSample{}
			h.Samples[i].WS["b"] = WSample{Occ: 2, Run: 2}
		}
		return h
	}
	if c := criterion(t, Check(borrowed(1)), "a reserved part never taken"); !c.Pass {
		t.Errorf("a lent part used while its lender is idle failed: %s", c.Measured)
	}
	if c := criterion(t, Check(borrowed(0)), "a reserved part never taken"); c.Pass {
		t.Errorf("a guarantee with nothing lent was taken and passed: %s", c.Measured)
	}
}

// A lender's task beyond its reserved part but inside its guarantee is
// judged by lent_wait; one inside the reserved part by guarantee_wait.
func TestALentTaskIsJudgedByLentWait(t *testing.T) {
	judged := func(lending int, lentWait time.Duration) Verdict {
		h := synthetic(t)
		h.WS[0].Guarantee, h.WS[0].LendingLimit = 1, lending
		h.P.Checks.GuaranteeWait = &Bound{Bound: Duration(500 * time.Millisecond)}
		h.P.Checks.LentWait = &Bound{Bound: Duration(lentWait)}
		return Check(h)
	}
	if c := criterion(t, judged(1, 2*time.Second), "a lender gets its lent pods back"); !c.Pass || strings.HasPrefix(c.Measured, "0 such tasks") {
		t.Errorf("a's tasks, claimed after 1 s, within a lent_wait of 2 s: %s", c.Measured)
	}
	if c := criterion(t, judged(1, 2*time.Second), "a guaranteed workspace gets its pods"); !c.Pass {
		t.Errorf("no task of a is in its reserved part: %s", c.Measured)
	}
	if c := criterion(t, judged(1, 500*time.Millisecond), "a lender gets its lent pods back"); c.Pass {
		t.Errorf("a lent task over lent_wait passed: %s", c.Measured)
	}
	if c := criterion(t, judged(0, 2*time.Second), "a guaranteed workspace gets its pods"); c.Pass {
		t.Errorf("with nothing lent, a's tasks are in its reserved part and over guarantee_wait: %s", c.Measured)
	}
}
