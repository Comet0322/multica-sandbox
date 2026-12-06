package main

import "math"

// The oracle: each workspace's entitlement in pods, computed from the rules
// docs/DEPLOYMENT.md states ("Task dispatch and fair sharing"), apart from
// internal/policy, so that the checker does not grade the policy by itself:
//
//   - a workspace's guarantee is kept for it while it has work queued; with
//     nothing queued, only its reserved part (guarantee - lending_limit) is,
//     and others may use the lent part; when the guarantees add up to more
//     than the pods, each is scaled down in proportion, the lent part
//     first;
//   - the pods beyond the guarantees go by weight, among the workspaces that
//     have work waiting (weighted water-filling), each capped by its quota
//     and by what it could use (occupied plus queued);
//   - nothing running is stopped: a workspace with nothing waiting keeps its
//     running pods (and its reserved part); its held and idle pods may be
//     deleted for the budget, so they are shared out. A borrowed pod counts
//     where the sample puts it, in the borrower's occupancy.
//
// Entitlements are fractional: pods are whole, so a workspace within one
// pod of its entitlement is as close as whole pods allow.

// Demand is one workspace's settings and state at a sample.
type Demand struct {
	Name         string
	Guarantee    int
	LendingLimit int
	Weight       int
	Quota        int
	Occupied     int
	Running      int
	Queued       int
}

// Guarantees scales the guarantees to pods: unchanged while they fit,
// in proportion otherwise.
func Guarantees(pods int, ds []Demand) map[string]float64 {
	total := 0
	for _, d := range ds {
		total += d.Guarantee
	}
	scale := 1.0
	if total > pods {
		scale = float64(pods) / float64(total)
	}
	out := map[string]float64{}
	for _, d := range ds {
		out[d.Name] = float64(d.Guarantee) * scale
	}
	return out
}

// Reserved is each workspace's reserved part in effect: guarantee less
// lending limit, at most its guarantee in effect (scaling takes the lent
// part first).
func Reserved(pods int, ds []Demand) map[string]float64 {
	g := Guarantees(pods, ds)
	out := map[string]float64{}
	for _, d := range ds {
		out[d.Name] = math.Min(float64(d.Guarantee-d.LendingLimit), g[d.Name])
	}
	return out
}

// Entitle is each workspace's entitlement out of budget pods.
func Entitle(budget int, ds []Demand) map[string]float64 {
	g, r := Guarantees(budget, ds), Reserved(budget, ds)
	out := map[string]float64{}
	rest := float64(budget)
	type claimant struct {
		name   string
		weight float64
		cap    float64
	}
	var want []claimant
	for _, d := range ds {
		if d.Queued == 0 {
			// It keeps its reserved part and its running pods; none of them
			// is shared out.
			out[d.Name] = math.Max(r[d.Name], float64(d.Running))
			rest -= out[d.Name]
			continue
		}
		out[d.Name] = g[d.Name]
		rest -= g[d.Name]
		limit := float64(d.Occupied + d.Queued)
		if d.Quota > 0 {
			limit = math.Min(limit, float64(d.Quota))
		}
		if c := limit - g[d.Name]; c > 0 {
			want = append(want, claimant{d.Name, float64(max(d.Weight, 1)), c})
		}
	}
	rest = math.Max(rest, 0)
	// Water-filling: share the rest by weight; a claimant capped below its
	// share takes its cap and leaves the remainder to the others.
	for len(want) > 0 && rest > 1e-9 {
		var weights float64
		for _, c := range want {
			weights += c.weight
		}
		level := rest / weights
		var next []claimant
		capped := false
		for _, c := range want {
			if c.weight*level >= c.cap {
				out[c.name] += c.cap
				rest -= c.cap
				capped = true
			} else {
				next = append(next, c)
			}
		}
		if !capped {
			for _, c := range want {
				out[c.name] += c.weight * level
			}
			rest = 0
		}
		want = next
	}
	return out
}

// demands are the workspaces' demands at a sample, from the profile's
// settings and the sample's counts.
func (h *History) demands(s *Sample) []Demand {
	var ds []Demand
	for _, w := range h.WS {
		ws, ok := s.WS[w.Name]
		if !ok {
			continue // not served (yet)
		}
		ds = append(ds, Demand{Name: w.Name, Guarantee: w.Guarantee, LendingLimit: w.LendingLimit, Weight: w.Weight, Quota: h.P.QuotaOf(w),
			Occupied: ws.Occ, Running: ws.Run, Queued: ws.Queued})
	}
	return ds
}

// Jain is Jain's fairness index of xs: 1 when all are equal, 1/n at worst.
func Jain(xs []float64) float64 {
	var sum, sq float64
	for _, x := range xs {
		sum += x
		sq += x * x
	}
	if sq == 0 {
		return math.NaN()
	}
	return sum * sum / (float64(len(xs)) * sq)
}
