package main

import (
	"bytes"
	"fmt"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Profile is one load scenario: the pods and the manager, the workspaces and
// what arrives in each, the phases, and the checks with their bounds. Every
// time in it is an offset from the run's start.
type Profile struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
	// Seed makes the arrivals and the simulated tasks repeatable.
	Seed uint64 `yaml:"seed"`
	// Mode is simulated (deploy/fake/simpods) or real (pods in kind).
	Mode    string      `yaml:"mode"`
	Pods    PodsSpec    `yaml:"pods"`
	Manager ManagerSpec `yaml:"manager"`
	// Sample is the inventory sampling interval (1s).
	Sample Duration `yaml:"sample"`
	// Drain bounds the wait after the last arrival for every task to end.
	Drain Duration `yaml:"drain"`
	// MaxLag is how late the driver may send an arrival; later fails the
	// run, since the waits are then not open-loop.
	MaxLag     Duration        `yaml:"max_lag"`
	Workspaces []WorkspaceSpec `yaml:"workspaces"`
	Phases     []Phase         `yaml:"phases"`
	// Steps cut the run into equal steps for a stress ramp.
	Steps  *StepsSpec `yaml:"steps"`
	Checks Checks     `yaml:"checks"`
}

// PodsSpec is the pool: the budget and its settings.
type PodsSpec struct {
	Budget int `yaml:"budget"`
	Warm   int `yaml:"warm"`
	// Start is how long a simulated pod takes to start.
	Start       Duration `yaml:"start"`
	HoldTimeout Duration `yaml:"hold_timeout"`
	Quota       int      `yaml:"quota"`
	// AgentConcurrency is each agent's max_concurrent_tasks in Multica.
	AgentConcurrency int `yaml:"agent_concurrency"`
}

// ManagerSpec is the manager's replicas and settings.
type ManagerSpec struct {
	Replicas int `yaml:"replicas"`
	// FailoverAt kills the leader outright (kill -9) at this offset.
	FailoverAt *Duration         `yaml:"failover_at"`
	Sync       Duration          `yaml:"sync"`
	Reconcile  Duration          `yaml:"reconcile"`
	Env        map[string]string `yaml:"env"`
}

// WorkspaceSpec is one workspace, or with Copies several alike.
type WorkspaceSpec struct {
	Name      string `yaml:"name"`
	Guarantee int    `yaml:"guarantee"`
	// LendingLimit is the part of the guarantee others may borrow while the
	// workspace has nothing queued (0 to Guarantee).
	LendingLimit int       `yaml:"lending_limit"`
	Weight       int       `yaml:"weight"`
	Quota        int       `yaml:"quota"`
	HoldTimeout  *Duration `yaml:"hold_timeout"`
	// Task is the distribution of a task's run time.
	Task     Dist    `yaml:"task"`
	FailRate float64 `yaml:"fail_rate"`
	// Priority mixes issue priorities by weight, e.g. {high: 1, none: 3}.
	Priority  map[string]float64 `yaml:"priority"`
	Arrivals  []ArrivalSpec      `yaml:"arrivals"`
	FollowUps *FollowUps         `yaml:"follow_ups"`
	Copies    *Copies            `yaml:"copies"`
}

// Copies makes Count workspaces of one spec, named NAME-01 on. With Steps,
// the copies join step by step: Steps[k] copies are served from step k on,
// each created by the driver when it joins, so that the manager serves only
// the workspaces of the current step. A Poisson arrival's rate is then the
// total across the copies served.
type Copies struct {
	Count int   `yaml:"count"`
	Steps []int `yaml:"steps"`
}

// FollowUps comment on an issue after its creation, which queues the
// issue's agent again: each comment draws another with Probability, up to
// Max per issue.
type FollowUps struct {
	Probability float64 `yaml:"probability"`
	After       Dist    `yaml:"after"`
	Max         int     `yaml:"max"`
}

// ArrivalSpec is one arrival process; exactly one field is set.
type ArrivalSpec struct {
	Poisson *Poisson `yaml:"poisson"`
	Burst   *Burst   `yaml:"burst"`
	Stairs  *Stairs  `yaml:"stairs"`
}

// Poisson opens issues at PerMinute on average, from From until Until.
type Poisson struct {
	PerMinute float64  `yaml:"per_minute"`
	From      Duration `yaml:"from"`
	Until     Duration `yaml:"until"`
}

// Burst opens Count issues at At, spread evenly over Spread.
type Burst struct {
	At     Duration `yaml:"at"`
	Count  int      `yaml:"count"`
	Spread Duration `yaml:"spread"`
}

// Stairs is a Poisson process whose rate steps: PerMinute[k] during the
// k-th Step from From.
type Stairs struct {
	PerMinute []float64 `yaml:"per_minute"`
	Step      Duration  `yaml:"step"`
	From      Duration  `yaml:"from"`
}

// Phase names a stretch of the run, for the report and the share check.
type Phase struct {
	Name  string   `yaml:"name"`
	From  Duration `yaml:"from"`
	Until Duration `yaml:"until"`
}

// StepsSpec cuts the run into Count steps of Every from From.
type StepsSpec struct {
	Every Duration `yaml:"every"`
	Count int      `yaml:"count"`
	From  Duration `yaml:"from"`
	// Dimension names what the ramp moves, for the report.
	Dimension string `yaml:"dimension"`
}

// Checks are the checker's bounds. The hard rules (budget, quota, a
// guarantee never taken, every task ended exactly once, no task stopped)
// always apply with no tolerance.
type Checks struct {
	Share         *ShareCheck `yaml:"share"`
	Starvation    *Bound      `yaml:"starvation"`
	GuaranteeWait *Bound      `yaml:"guarantee_wait"`
	// LentWait bounds the claim of a lender's task beyond its reserved part
	// but inside its guarantee: the longest task, a pod start and two ticks.
	LentWait    *Bound         `yaml:"lent_wait"`
	Waits       *WaitCheck     `yaml:"waits"`
	FailoverGap *Duration      `yaml:"failover_gap"`
	Order       *OrderCheck    `yaml:"order"`
	Priority    *PriorityCheck `yaml:"priority"`
	HoldHits    *HoldCheck     `yaml:"hold_hits"`
	Knee        *KneeCheck     `yaml:"knee"`
}

// ShareCheck compares each backlogged workspace's occupied pods with its
// entitlement in every sample of the phases, after Settle from each phase's
// start: within Within pods in at least Fraction of them, and on average
// within MeanWithin.
type ShareCheck struct {
	Phases     []string `yaml:"phases"`
	Settle     Duration `yaml:"settle"`
	Within     float64  `yaml:"within"`
	Fraction   float64  `yaml:"fraction"`
	MeanWithin float64  `yaml:"mean_within"`
}

// Bound is a time bound.
type Bound struct {
	Bound Duration `yaml:"bound"`
}

// WaitCheck bounds each workspace's queued-to-claimed wait.
type WaitCheck struct {
	Max          Duration             `yaml:"max"`
	P95          Duration             `yaml:"p95"`
	PerWorkspace map[string]WaitBound `yaml:"per_workspace"`
}

// WaitBound overrides the bounds for one workspace.
type WaitBound struct {
	Max Duration `yaml:"max"`
	P95 Duration `yaml:"p95"`
}

// OrderCheck checks the pick rule at every claim: the workspace claimed for
// had the fewest pods beyond its guarantee per unit of weight among those
// waiting, and between equals the longest-waiting task.
type OrderCheck struct {
	Fraction     float64 `yaml:"fraction"`
	TiesFraction float64 `yaml:"ties_fraction"`
}

// PriorityCheck bounds the claims made while a task of higher priority of
// the same workspace waited.
type PriorityCheck struct {
	MaxInversions float64 `yaml:"max_inversions"`
}

// HoldCheck bounds the share of follow-ups within their hold that land on
// their issue's pod.
type HoldCheck struct {
	Min float64 `yaml:"min"`
}

// KneeCheck says when a step is past the knee: completions under
// Completion of the arrivals, a queue that keeps growing, or a p95 wait over
// WaitFactor times the first step's. A step whose queue length and wait do
// not satisfy Little's law within LittleTolerance is discarded.
type KneeCheck struct {
	Completion      float64 `yaml:"completion"`
	WaitFactor      float64 `yaml:"wait_factor"`
	LittleTolerance float64 `yaml:"little_tolerance"`
	// AfterStep fails the run when the knee comes at or before this step
	// (1-based); 0 only reports it.
	AfterStep int `yaml:"after_step"`
}

// Duration is a time.Duration written as Go syntax ("90s") in a profile.
type Duration time.Duration

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	if n.Value == "0" {
		*d = 0
		return nil
	}
	v, err := time.ParseDuration(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: %q is not a duration like 90s or 5m", n.Line, n.Value)
	}
	*d = Duration(v)
	return nil
}

func (d Duration) D() time.Duration { return time.Duration(d) }
func (d Duration) S() float64       { return time.Duration(d).Seconds() }

// Dist is a distribution of durations; exactly one field is set.
type Dist struct {
	Fixed       *Duration  `yaml:"fixed"`
	Uniform     []Duration `yaml:"uniform"`
	Exponential *Duration  `yaml:"exponential"`
	LogNormal   *struct {
		Median Duration `yaml:"median"`
		P95    Duration `yaml:"p95"`
	} `yaml:"lognormal"`
}

// Spec is the distribution as simpods' SIMPODS_DURATION reads it.
func (d Dist) Spec() string {
	f := func(v Duration) string { return strconv.FormatFloat(v.S(), 'f', -1, 64) }
	switch {
	case d.Fixed != nil:
		return "fixed:" + f(*d.Fixed)
	case len(d.Uniform) == 2:
		return "uniform:" + f(d.Uniform[0]) + ":" + f(d.Uniform[1])
	case d.Exponential != nil:
		return "exp:" + f(*d.Exponential)
	case d.LogNormal != nil:
		return "lognormal:" + f(d.LogNormal.Median) + ":" + f(d.LogNormal.P95)
	}
	return ""
}

// Mean is the distribution's mean in seconds.
func (d Dist) Mean() float64 {
	switch {
	case d.Fixed != nil:
		return d.Fixed.S()
	case len(d.Uniform) == 2:
		return (d.Uniform[0].S() + d.Uniform[1].S()) / 2
	case d.Exponential != nil:
		return d.Exponential.S()
	case d.LogNormal != nil:
		sigma := math.Log(d.LogNormal.P95.S()/d.LogNormal.Median.S()) / 1.6449
		return d.LogNormal.Median.S() * math.Exp(sigma*sigma/2)
	}
	return 0
}

// Median is the distribution's median in seconds, the fake agent's sleep on
// real pods.
func (d Dist) Median() float64 {
	switch {
	case d.Exponential != nil:
		return d.Exponential.S() * math.Ln2
	case d.LogNormal != nil:
		return d.LogNormal.Median.S()
	}
	return d.Mean()
}

// Draw draws one duration in seconds with u, a source of uniform and
// normal numbers.
func (d Dist) Draw(r interface {
	Float64() float64
	ExpFloat64() float64
	NormFloat64() float64
}) float64 {
	switch {
	case d.Fixed != nil:
		return d.Fixed.S()
	case len(d.Uniform) == 2:
		return d.Uniform[0].S() + r.Float64()*(d.Uniform[1].S()-d.Uniform[0].S())
	case d.Exponential != nil:
		return r.ExpFloat64() * d.Exponential.S()
	case d.LogNormal != nil:
		sigma := math.Log(d.LogNormal.P95.S()/d.LogNormal.Median.S()) / 1.6449
		return d.LogNormal.Median.S() * math.Exp(sigma*r.NormFloat64())
	}
	return 0
}

func (d Dist) check(what string) error {
	n := 0
	if d.Fixed != nil {
		n++
	}
	if d.Uniform != nil {
		n++
		if len(d.Uniform) != 2 || d.Uniform[0] > d.Uniform[1] {
			return fmt.Errorf("%s: uniform wants [min, max]", what)
		}
	}
	if d.Exponential != nil {
		n++
	}
	if d.LogNormal != nil {
		n++
		if d.LogNormal.Median <= 0 || d.LogNormal.P95 < d.LogNormal.Median {
			return fmt.Errorf("%s: lognormal wants 0 < median <= p95", what)
		}
	}
	if n != 1 {
		return fmt.Errorf("%s: give exactly one of fixed, uniform, exponential, lognormal", what)
	}
	return nil
}

var priorities = []string{"none", "low", "medium", "high", "urgent"}

// Workspace is one workspace of the run, copies expanded.
type Workspace struct {
	WorkspaceSpec
	// Index orders the workspaces, for colours and seeds.
	Index int
	// JoinStep is the step from which the workspace is served; -1 when it is
	// created before the run.
	JoinStep int
	// CopyOf names the spec of a copy, empty for a single workspace.
	CopyOf string
}

// LoadProfile reads and checks a profile.
func LoadProfile(path string) (*Profile, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	var p Profile
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	p.defaults()
	if err := p.check(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &p, nil
}

func (p *Profile) defaults() {
	if p.Mode == "" {
		p.Mode = "simulated"
	}
	if p.Sample == 0 {
		p.Sample = Duration(time.Second)
	}
	if p.Drain == 0 {
		p.Drain = Duration(10 * time.Minute)
	}
	if p.MaxLag == 0 {
		p.MaxLag = Duration(5 * time.Second)
	}
	if p.Pods.Warm == 0 {
		p.Pods.Warm = 2
	}
	if p.Pods.Start == 0 {
		p.Pods.Start = Duration(5 * time.Second)
	}
	if p.Pods.AgentConcurrency == 0 {
		p.Pods.AgentConcurrency = max(p.Pods.Budget, 10)
	}
	if p.Manager.Replicas == 0 {
		p.Manager.Replicas = 2
	}
	if p.Manager.Sync == 0 {
		p.Manager.Sync = Duration(5 * time.Second)
	}
	if p.Manager.Reconcile == 0 {
		p.Manager.Reconcile = Duration(30 * time.Second)
	}
	for i := range p.Workspaces {
		if p.Workspaces[i].Weight == 0 {
			p.Workspaces[i].Weight = 1
		}
	}
	if k := p.Checks.Knee; k != nil {
		if k.Completion == 0 {
			k.Completion = 0.95
		}
		if k.WaitFactor == 0 {
			k.WaitFactor = 2
		}
		if k.LittleTolerance == 0 {
			k.LittleTolerance = 0.1
		}
	}
	if s := p.Checks.Share; s != nil {
		if s.Within == 0 {
			s.Within = 1
		}
		if s.Fraction == 0 {
			s.Fraction = 0.95
		}
		if s.MeanWithin == 0 {
			s.MeanWithin = 0.5
		}
	}
}

func (p *Profile) check() error {
	switch {
	case p.Name == "":
		return fmt.Errorf("name is required")
	case p.Mode != "simulated" && p.Mode != "real":
		return fmt.Errorf("mode %q: simulated or real", p.Mode)
	case p.Pods.Budget < 1:
		return fmt.Errorf("pods.budget must be at least 1")
	case p.Pods.Warm < 1 || p.Pods.Warm > p.Pods.Budget:
		return fmt.Errorf("pods.warm must be between 1 and the budget")
	case p.Manager.Replicas != 1 && p.Manager.Replicas != 2:
		return fmt.Errorf("manager.replicas: 1 or 2")
	case p.Manager.FailoverAt != nil && p.Manager.Replicas != 2:
		return fmt.Errorf("manager.failover_at needs two replicas")
	case len(p.Workspaces) == 0:
		return fmt.Errorf("at least one workspace")
	}
	seen := map[string]bool{}
	for _, w := range p.Workspaces {
		what := "workspace " + w.Name
		if w.Name == "" || strings.ToLower(w.Name) != w.Name || strings.ContainsAny(w.Name, " _/") || seen[w.Name] {
			return fmt.Errorf("%s: names are unique, lower case, letters, digits and dashes", what)
		}
		seen[w.Name] = true
		if w.Guarantee < 0 || w.Weight < 1 || w.Quota < 0 || w.FailRate < 0 || w.FailRate > 1 {
			return fmt.Errorf("%s: guarantee and quota >= 0, weight >= 1, fail_rate in [0, 1]", what)
		}
		if w.LendingLimit < 0 || w.LendingLimit > w.Guarantee {
			return fmt.Errorf("%s: lending_limit from 0 to the guarantee", what)
		}
		if w.LendingLimit > 0 && p.Checks.GuaranteeWait != nil && p.Checks.LentWait == nil {
			return fmt.Errorf("%s lends: checks.guarantee_wait needs checks.lent_wait", what)
		}
		if err := w.Task.check(what + ": task"); err != nil {
			return err
		}
		for k := range w.Priority {
			if !slices.Contains(priorities, k) {
				return fmt.Errorf("%s: priority %q is not one of %v", what, k, priorities)
			}
		}
		for i, a := range w.Arrivals {
			n := 0
			for _, set := range []bool{a.Poisson != nil, a.Burst != nil, a.Stairs != nil} {
				if set {
					n++
				}
			}
			if n != 1 {
				return fmt.Errorf("%s: arrival %d: give exactly one of poisson, burst, stairs", what, i+1)
			}
			if a.Poisson != nil && (a.Poisson.PerMinute <= 0 || a.Poisson.Until <= a.Poisson.From) {
				return fmt.Errorf("%s: arrival %d: poisson wants per_minute > 0 and until > from", what, i+1)
			}
			if a.Stairs != nil && (len(a.Stairs.PerMinute) == 0 || a.Stairs.Step <= 0) {
				return fmt.Errorf("%s: arrival %d: stairs wants per_minute steps and a step", what, i+1)
			}
			if a.Burst != nil && a.Burst.Count < 1 {
				return fmt.Errorf("%s: arrival %d: burst wants count >= 1", what, i+1)
			}
		}
		if f := w.FollowUps; f != nil {
			if f.Probability < 0 || f.Probability > 1 || f.Max < 1 {
				return fmt.Errorf("%s: follow_ups want probability in [0, 1] and max >= 1", what)
			}
			if err := f.After.check(what + ": follow_ups.after"); err != nil {
				return err
			}
		}
		if c := w.Copies; c != nil {
			if c.Count < 1 {
				return fmt.Errorf("%s: copies.count >= 1", what)
			}
			if len(c.Steps) > 0 {
				if p.Steps == nil || len(c.Steps) != p.Steps.Count || c.Steps[len(c.Steps)-1] != c.Count || !slices.IsSorted(c.Steps) || c.Steps[0] < 1 {
					return fmt.Errorf("%s: copies.steps wants one rising count per step, from 1, ending at copies.count", what)
				}
				for _, a := range w.Arrivals {
					if a.Poisson == nil {
						return fmt.Errorf("%s: copies that join by step take poisson arrivals only", what)
					}
				}
			}
		}
	}
	if s := p.Steps; s != nil && (s.Count < 1 || s.Every <= 0) {
		return fmt.Errorf("steps want count >= 1 and every > 0")
	}
	if s := p.Checks.Share; s != nil {
		for _, ph := range s.Phases {
			if !slices.ContainsFunc(p.Phases, func(x Phase) bool { return x.Name == ph }) {
				return fmt.Errorf("checks.share: no phase %q", ph)
			}
		}
	}
	if p.Checks.Knee != nil && p.Steps == nil {
		return fmt.Errorf("checks.knee needs steps")
	}
	if p.Checks.FailoverGap != nil && p.Manager.FailoverAt == nil {
		return fmt.Errorf("checks.failover_gap needs manager.failover_at")
	}
	return nil
}

// Expanded lists the run's workspaces, copies expanded, in profile order.
func (p *Profile) Expanded() []Workspace {
	var out []Workspace
	for _, w := range p.Workspaces {
		if w.Copies == nil {
			out = append(out, Workspace{WorkspaceSpec: w, Index: len(out), JoinStep: -1})
			continue
		}
		for i := range w.Copies.Count {
			c := Workspace{WorkspaceSpec: w, Index: len(out), JoinStep: -1, CopyOf: w.Name}
			c.Name = fmt.Sprintf("%s-%02d", w.Name, i+1)
			if len(w.Copies.Steps) > 0 {
				c.JoinStep = slices.IndexFunc(w.Copies.Steps, func(n int) bool { return n > i })
				if c.JoinStep == 0 {
					c.JoinStep = -1 // served from the start
				}
			}
			out = append(out, c)
		}
	}
	return out
}

// StepStart is the offset of step k.
func (p *Profile) StepStart(k int) float64 {
	return p.Steps.From.S() + float64(k)*p.Steps.Every.S()
}

// LastArrival is the offset of the last arrival process's end, before
// follow-ups.
func (p *Profile) LastArrival() float64 {
	var end float64
	for _, w := range p.Workspaces {
		for _, a := range w.Arrivals {
			switch {
			case a.Poisson != nil:
				end = max(end, a.Poisson.Until.S())
			case a.Burst != nil:
				end = max(end, a.Burst.At.S()+a.Burst.Spread.S())
			case a.Stairs != nil:
				end = max(end, a.Stairs.From.S()+float64(len(a.Stairs.PerMinute))*a.Stairs.Step.S())
			}
		}
	}
	return end
}

// Overrides is the manager's overrides file for the run's workspaces,
// keyed by slug.
func (p *Profile) Overrides(slug func(name string) string) string {
	var b strings.Builder
	// Workspaces that join later are listed too: the manager applies an
	// entry once its slug exists.
	for _, w := range p.Expanded() {
		fmt.Fprintf(&b, "%s:\n  guarantee: %d\n  weight: %d\n", slug(w.Name), w.Guarantee, w.Weight)
		if w.LendingLimit > 0 {
			fmt.Fprintf(&b, "  lending_limit: %d\n", w.LendingLimit)
		}
		if w.Quota > 0 {
			fmt.Fprintf(&b, "  quota: %d\n", w.Quota)
		}
		if w.HoldTimeout != nil {
			fmt.Fprintf(&b, "  hold_timeout: %s\n", w.HoldTimeout.D())
		}
	}
	return b.String()
}

// HoldOf is the workspace's hold timeout in seconds.
func (p *Profile) HoldOf(w Workspace) float64 {
	if w.HoldTimeout != nil {
		return w.HoldTimeout.S()
	}
	return p.Pods.HoldTimeout.S()
}

// QuotaOf is the workspace's quota, 0 for none.
func (p *Profile) QuotaOf(w Workspace) int {
	if w.Quota > 0 {
		return w.Quota
	}
	return p.Pods.Quota
}
