package main

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// StepStats are one ramp step's numbers. Rates are per second.
type StepStats struct {
	K          int     `json:"step"`
	From       float64 `json:"from"`
	Until      float64 `json:"until"`
	Workspaces int     `json:"workspaces"`
	Offered    float64 `json:"offered"`
	Queued     float64 `json:"queued_rate"`
	Claimed    float64 `json:"claimed"`
	Completed  float64 `json:"completed"`
	WaitP50    float64 `json:"wait_p50"`
	WaitP95    float64 `json:"wait_p95"`
	WaitP99    float64 `json:"wait_p99"`
	WaitMean   float64 `json:"wait_mean"`
	QueueMean  float64 `json:"queue_mean"`
	QueueRise  float64 `json:"queue_rise"`
	// QueueTasks is the mean queue from the tasks themselves: the time each
	// spent queued within the step over the step's length, Little's L = λW
	// on the sample path, whatever the queue does across the step's ends.
	// Little is its gap to the sampled QueueMean relative to the larger;
	// LittleOK when within the tolerance, or within what Multica's
	// whole-second created_at adds (the step's arrival rate x 1 s) plus
	// half a task.
	QueueTasks float64 `json:"queue_tasks"`
	Little     float64 `json:"little"`
	LittleOK   bool    `json:"little_ok"`
	TickMean   float64 `json:"tick_mean"`
	TickMax    float64 `json:"tick_max"`
	Pending    float64 `json:"pending_mean"`
	Claim      float64 `json:"claim_mean"`
	Write      float64 `json:"write_mean"`
	CPUPct     float64 `json:"cpu_pct"`
	RSSMiB     float64 `json:"rss_mib"`
	InvP95     float64 `json:"inventory_p95_ms"`
	APIP95     float64 `json:"api_p95_ms"`
	Past       string  `json:"past_knee,omitempty"`
}

// Knee is the first step past the knee and why.
type Knee struct {
	Step   int    `json:"step"`
	Reason string `json:"reason"`
}

// Ceiling is the expected sustainable claim rate, written before the run
// from the profile: one claim per dispatch tick, and the pods over the mean
// task time; the lower one limits. Measured uses the tick's measured length
// where it exceeds the interval.
type Ceiling struct {
	Tick     float64 `json:"tick"`
	Pods     float64 `json:"pods"`
	Expected float64 `json:"expected"`
	Measured float64 `json:"measured"`
}

// dispatchInterval is the manager's dispatch tick.
func (p *Profile) dispatchInterval() float64 {
	if v, ok := p.Manager.Env["SANDBOX_POOL_WAKE_INTERVAL"]; ok {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d.Seconds()
		}
	}
	return 1
}

// meanTask is the mean task time over the workspaces that get tasks.
func (p *Profile) meanTask() float64 {
	var xs []float64
	for _, w := range p.Workspaces {
		if len(w.Arrivals) > 0 {
			xs = append(xs, w.Task.Mean())
		}
	}
	return mean(xs)
}

// ExpectedCeiling is the ceiling from the profile alone.
func ExpectedCeiling(p *Profile) Ceiling {
	c := Ceiling{Tick: 1 / p.dispatchInterval(), Pods: float64(p.Pods.Budget) / p.meanTask()}
	c.Expected = math.Min(c.Tick, c.Pods)
	return c
}

func stepStats(h *History) ([]StepStats, *Knee, *Ceiling) {
	p := h.P
	var durs []float64
	for _, t := range h.Tasks {
		durs = append(durs, t.Ended-t.Started)
	}
	d := mean(durs)
	if math.IsNaN(d) {
		d = p.meanTask()
	}
	var out []StepStats
	for k := range p.Steps.Count {
		from, until := p.StepStart(k), p.StepStart(k+1)
		length := until - from
		in := func(t float64) bool { return t >= from && t < until }
		st := StepStats{K: k + 1, From: from, Until: until}
		var waits []float64
		created, claimed, completed := 0, 0, 0
		end := h.Run.End - h.Run.T0
		var queuedFor float64
		for _, t := range h.Tasks {
			out := t.Claimed
			if math.IsNaN(out) {
				out = end
			}
			queuedFor += math.Max(0, math.Min(out, until)-math.Max(t.Created, from))
			if in(t.Created) {
				created++
				waits = append(waits, t.WaitClaim())
			}
			if in(t.Claimed) {
				claimed++
			}
			// Completions lag arrivals by a task's time.
			if t.Ended >= from+d && t.Ended < until+d {
				completed++
			}
		}
		offered := 0
		var api []float64
		for _, a := range h.Arrivals {
			if in(a.At) {
				offered++
				api = append(api, a.LatMS)
			}
		}
		st.Offered, st.Queued = float64(offered)/length, float64(created)/length
		st.Claimed, st.Completed = float64(claimed)/length, float64(completed)/length
		st.WaitP50, st.WaitP95, st.WaitP99, st.WaitMean = Percentile(waits, 50), Percentile(waits, 95), Percentile(waits, 99), mean(waits)
		st.APIP95 = Percentile(api, 95)

		var qs, qt, inv []float64
		var prev *Sample
		var tick, pend, clm, wr Timing
		tickMax := 0.0
		cpu := map[string]float64{}
		var ws []float64
		for i := range h.Samples {
			s := &h.Samples[i]
			if !in(s.T) {
				continue
			}
			inv = append(inv, s.LatMS)
			for name, pr := range s.Procs {
				st.RSSMiB = math.Max(st.RSSMiB, pr.RSSMiB)
				if prev != nil {
					if q, ok := prev.Procs[name]; ok && q.PID == pr.PID && pr.CPU >= q.CPU {
						cpu[name] += pr.CPU - q.CPU
					}
				}
			}
			if s.OK {
				q := 0
				for _, w := range s.WS {
					q += w.Queued
				}
				qs, qt = append(qs, float64(q)), append(qt, s.T)
				ws = append(ws, float64(len(s.WS)))
				if prev != nil && prev.OK && s.Timings != nil && prev.Timings != nil {
					dt := diff(prev.Timings.DispatchTick, s.Timings.DispatchTick)
					if dt.Count > 0 {
						tickMax = math.Max(tickMax, dt.SecondsTotal/float64(dt.Count))
					}
					tick = plus(tick, dt)
					pend = plus(pend, diff(prev.Timings.PendingRead, s.Timings.PendingRead))
					clm = plus(clm, diff(prev.Timings.Claim, s.Timings.Claim))
					wr = plus(wr, diff(prev.Timings.RecordWrite, s.Timings.RecordWrite))
				}
			}
			prev = s
		}
		// The median: a step's new workspaces join half a minute early.
		st.Workspaces = int(Percentile(ws, 50))
		st.TickMean, st.TickMax = avg(tick), tickMax
		st.Pending, st.Claim, st.Write = avg(pend), avg(clm), avg(wr)
		for _, c := range cpu {
			st.CPUPct += 100 * c / length
		}
		st.InvP95 = Percentile(inv, 95)
		st.QueueMean = mean(qs)
		st.QueueRise = rise(qt, qs, from+length/2)
		st.QueueTasks = queuedFor / length
		gap := math.Abs(st.QueueMean - st.QueueTasks)
		st.Little = gap / math.Max(math.Max(st.QueueMean, st.QueueTasks), 1e-9)
		tol := 0.1
		if p.Checks.Knee != nil {
			tol = p.Checks.Knee.LittleTolerance
		}
		st.LittleOK = st.Little <= tol || gap <= st.Queued*1+0.5
		out = append(out, st)
	}
	c := ExpectedCeiling(p)
	worstTick := 0.0
	for _, st := range out {
		if !math.IsNaN(st.TickMean) {
			worstTick = math.Max(worstTick, st.TickMean)
		}
	}
	c.Measured = math.Min(1/math.Max(p.dispatchInterval(), worstTick), float64(p.Pods.Budget)/d)
	return out, findKnee(p, out), &c
}

// findKnee marks the steps past the knee and returns the first.
func findKnee(p *Profile, steps []StepStats) *Knee {
	kc := p.Checks.Knee
	if kc == nil {
		kc = &KneeCheck{Completion: 0.95, WaitFactor: 2}
	}
	base := math.NaN()
	var knee *Knee
	for i := range steps {
		st := &steps[i]
		if !st.LittleOK {
			st.Past = "discarded: Little's law off by " + fmt.Sprintf("%.0f%%", 100*st.Little)
			continue
		}
		if math.IsNaN(base) {
			base = math.Max(st.WaitP95, p.dispatchInterval())
		}
		var why []string
		if st.Offered > 0 && st.Completed < kc.Completion*st.Offered {
			why = append(why, fmt.Sprintf("completed %.2f/s < %.0f%% of %.2f/s offered", st.Completed, 100*kc.Completion, st.Offered))
		}
		if st.QueueRise >= 5 {
			why = append(why, fmt.Sprintf("queue rose by %.0f in the step's second half", st.QueueRise))
		}
		if st.WaitP95 > kc.WaitFactor*base {
			why = append(why, fmt.Sprintf("p95 wait %s > %.0fx the first step's %s", secs(st.WaitP95), kc.WaitFactor, secs(base)))
		}
		if len(why) > 0 {
			st.Past = strings.Join(why, "; ")
			if knee == nil {
				knee = &Knee{Step: st.K, Reason: st.Past}
			}
		}
	}
	return knee
}

func kneeCriteria(h *History, steps []StepStats, k *Knee, c *Ceiling) []Criterion {
	discarded := 0
	for _, st := range steps {
		if !st.LittleOK {
			discarded++
		}
	}
	out := []Criterion{{Name: "ceiling (expected before the run)", Info: true, Pass: true,
		Expected: fmt.Sprintf("min(1 claim per %.0f s tick = %.2f/s, %d pods / %.0f s mean task = %.2f/s) = %.2f/s",
			h.P.dispatchInterval(), c.Tick, h.P.Pods.Budget, h.P.meanTask(), c.Pods, c.Expected),
		Measured: fmt.Sprintf("%.2f/s with the measured tick and task times", c.Measured)}}
	m := "no knee within the ramp"
	if k != nil {
		m = fmt.Sprintf("step %d: %s", k.Step, k.Reason)
		if k.Step > 1 {
			m += fmt.Sprintf("; sustainable: step %d (%.2f/s offered)", k.Step-1, steps[k.Step-2].Offered)
		}
	}
	kn := Criterion{Name: "knee", Info: true, Pass: true, Expected: "first step with completions < 95% of arrivals, a growing queue, or p95 wait doubled", Measured: m}
	if kc := h.P.Checks.Knee; kc != nil && kc.AfterStep > 0 {
		kn.Info = false
		kn.Expected = fmt.Sprintf("no knee at or before step %d", kc.AfterStep)
		kn.Pass = k == nil || k.Step > kc.AfterStep
	}
	out = append(out, kn, Criterion{Name: "Little's law per step", Info: true, Pass: true,
		Expected: "the sampled mean queue matches the tasks' own time queued in the step (L = λW), within the tolerance; a step that fails it is discarded",
		Measured: fmt.Sprintf("%d of %d steps discarded", discarded, len(steps))})
	return out
}

func diff(a, b Timing) Timing {
	if b.Count < a.Count {
		return Timing{} // the leader changed and its counters began again
	}
	return Timing{Count: b.Count - a.Count, SecondsTotal: b.SecondsTotal - a.SecondsTotal}
}

func plus(a, b Timing) Timing {
	return Timing{Count: a.Count + b.Count, SecondsTotal: a.SecondsTotal + b.SecondsTotal}
}

func avg(t Timing) float64 {
	if t.Count == 0 {
		return math.NaN()
	}
	return t.SecondsTotal / float64(t.Count)
}

// rise is how much a least-squares line through the points after mid rises
// over them.
func rise(ts, ys []float64, mid float64) float64 {
	var n, sx, sy, sxx, sxy, lo, hi float64
	lo, hi = math.Inf(1), math.Inf(-1)
	for i, t := range ts {
		if t < mid {
			continue
		}
		n++
		sx += t
		sy += ys[i]
		sxx += t * t
		sxy += t * ys[i]
		lo, hi = math.Min(lo, t), math.Max(hi, t)
	}
	if n < 3 || sxx*n-sx*sx == 0 {
		return 0
	}
	slope := (n*sxy - sx*sy) / (n*sxx - sx*sx)
	return slope * (hi - lo)
}
