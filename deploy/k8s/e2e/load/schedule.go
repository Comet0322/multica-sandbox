package main

import (
	"math/rand/v2"
	"sort"
)

// Arrival is one planned arrival: a new issue assigned to its workspace's
// agent, or a follow-up comment on an earlier one. The schedule is drawn
// from the profile's seed before the run, so the load does not depend on
// how the manager keeps up (an open model).
type Arrival struct {
	// At is the intended offset from the run's start, in seconds.
	At float64 `json:"at"`
	WS string  `json:"ws"`
	// Issue numbers the run's issues in order of creation; a follow-up
	// names the issue it comments on.
	Issue int `json:"issue"`
	// FollowUp is 0 for the issue itself, n for its n-th follow-up.
	FollowUp int    `json:"follow_up"`
	Priority string `json:"priority"`
}

// segment is a stretch of constant Poisson rate, per second.
type segment struct{ from, until, rate float64 }

// Schedule draws the run's arrivals, sorted by time.
func Schedule(p *Profile) []Arrival {
	type issue struct {
		at  float64
		w   Workspace
		pri string
		// local numbers the issue within its workspace, for its own
		// follow-up stream.
		local int
	}
	var issues []issue
	for _, w := range p.Expanded() {
		rng := rand.New(rand.NewPCG(p.Seed, uint64(w.Index)+1))
		var times []float64
		for _, a := range w.Arrivals {
			switch {
			case a.Poisson != nil:
				times = append(times, poisson(rng, copySegments(p, w, a.Poisson))...)
			case a.Stairs != nil:
				var segs []segment
				for k, r := range a.Stairs.PerMinute {
					from := a.Stairs.From.S() + float64(k)*a.Stairs.Step.S()
					segs = append(segs, segment{from, from + a.Stairs.Step.S(), r / 60})
				}
				times = append(times, poisson(rng, segs)...)
			case a.Burst != nil:
				for i := range a.Burst.Count {
					times = append(times, a.Burst.At.S()+a.Burst.Spread.S()*float64(i)/float64(a.Burst.Count))
				}
			}
		}
		sort.Float64s(times)
		prng := rand.New(rand.NewPCG(p.Seed, 1<<32+uint64(w.Index)))
		for i, t := range times {
			issues = append(issues, issue{at: t, w: w, pri: pickPriority(prng, w.Priority), local: i})
		}
	}
	sort.SliceStable(issues, func(i, j int) bool { return issues[i].at < issues[j].at })
	var out []Arrival
	for n, is := range issues {
		out = append(out, Arrival{At: is.at, WS: is.w.Name, Issue: n, Priority: is.pri})
		f := is.w.FollowUps
		if f == nil {
			continue
		}
		frng := rand.New(rand.NewPCG(p.Seed, 2<<32+uint64(is.w.Index)<<20+uint64(is.local)))
		at := is.at
		for k := 1; k <= f.Max && frng.Float64() < f.Probability; k++ {
			at += f.After.Draw(frng)
			out = append(out, Arrival{At: at, WS: is.w.Name, Issue: n, FollowUp: k, Priority: is.pri})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At < out[j].At })
	return out
}

// copySegments is a Poisson process's rate over time for the workspace: for
// a copy that joins by step, its share of the total while it is served.
func copySegments(p *Profile, w Workspace, a *Poisson) []segment {
	from, until, rate := a.From.S(), a.Until.S(), a.PerMinute/60
	if w.Copies == nil || len(w.Copies.Steps) == 0 {
		return []segment{{from, until, rate}}
	}
	var segs []segment
	for k, n := range w.Copies.Steps {
		if w.JoinStep > k {
			continue
		}
		s, e := p.StepStart(k), p.StepStart(k+1)
		if k == 0 {
			s = 0
		}
		s, e = max(s, from), min(e, until)
		if e > s {
			segs = append(segs, segment{s, e, rate / float64(n)})
		}
	}
	return segs
}

// poisson draws the arrival times of a Poisson process over the segments.
func poisson(rng *rand.Rand, segs []segment) []float64 {
	var out []float64
	for _, s := range segs {
		if s.rate <= 0 {
			continue
		}
		for t := s.from + rng.ExpFloat64()/s.rate; t < s.until; t += rng.ExpFloat64() / s.rate {
			out = append(out, t)
		}
	}
	return out
}

// pickPriority draws a priority from the weights; none without any.
func pickPriority(rng *rand.Rand, mix map[string]float64) string {
	var total float64
	for _, name := range priorities {
		total += mix[name]
	}
	if total <= 0 {
		return "none"
	}
	x := rng.Float64() * total
	for _, name := range priorities {
		if x < mix[name] {
			return name
		}
		x -= mix[name]
	}
	return "none"
}
