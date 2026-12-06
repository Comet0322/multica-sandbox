// Command sandbox-load drives and judges the load test of
// deploy/k8s/e2e/load.sh: a profile (profiles/*.yaml) describes the pods,
// the workspaces and what arrives in each; the driver sends the arrivals
// open-loop from a seeded schedule and samples the manager; the checker
// judges the recorded history and writes the report.
//
//	sandbox-load plan -profile P                 the schedule's shape and the expected ceiling
//	sandbox-load settings -profile P             the run's settings, as shell assignments
//	sandbox-load names -profile P                the workspaces made before the run
//	sandbox-load overrides -profile P -run R     the manager's overrides file
//	sandbox-load drive -profile P -state DIR ... run the load (load.sh starts it)
//	sandbox-load report -profile P -state DIR    check the history, write report.html; exit 1 on a failed criterion
package main

import (
	"flag"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
)

func main() {
	log.SetFlags(log.Ltime)
	log.SetPrefix("sandbox-load: ")
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: sandbox-load plan|settings|names|overrides|drive|report -profile P ...")
		os.Exit(2)
	}
	var err error
	args := os.Args[2:]
	switch os.Args[1] {
	case "plan":
		err = withProfile(args, func(p *Profile, _ *flag.FlagSet) error { fmt.Print(Plan(p)); return nil })
	case "settings":
		err = withProfile(args, func(p *Profile, _ *flag.FlagSet) error { fmt.Print(Settings(p)); return nil })
	case "names":
		err = withProfile(args, func(p *Profile, _ *flag.FlagSet) error {
			for _, w := range p.Expanded() {
				if w.JoinStep < 0 {
					fmt.Println(w.Name)
				}
			}
			return nil
		})
	case "overrides":
		run := ""
		err = withProfile(args, func(p *Profile, _ *flag.FlagSet) error {
			fmt.Print(p.Overrides(func(n string) string { return "e2e-" + run + "-" + n }))
			return nil
		}, func(fs *flag.FlagSet) { fs.StringVar(&run, "run", "", "the run's name") })
	case "drive":
		err = drive(args)
	case "report":
		err = report(args)
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		log.Print(err)
		if err == errFailed {
			os.Exit(1)
		}
		os.Exit(2)
	}
}

var errFailed = fmt.Errorf("a criterion failed")

func newFlags(name string) *flag.FlagSet { return flag.NewFlagSet(name, flag.ContinueOnError) }

func withProfile(args []string, do func(*Profile, *flag.FlagSet) error, extra ...func(*flag.FlagSet)) error {
	fs := newFlags("sandbox-load")
	path := fs.String("profile", "", "profile file")
	for _, e := range extra {
		e(fs)
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	p, err := LoadProfile(*path)
	if err != nil {
		return err
	}
	return do(p, fs)
}

// Plan describes the profile's load before the run: arrivals and offered
// work per workspace, against the pods and the expected ceiling.
func Plan(p *Profile) string {
	var b strings.Builder
	plan := Schedule(p)
	per := map[string][2]int{}
	for _, a := range plan {
		c := per[a.WS]
		c[min(a.FollowUp, 1)]++
		per[a.WS] = c
	}
	c := ExpectedCeiling(p)
	fmt.Fprintf(&b, "profile %s (%s pods): %d pods, %d warm, %d replica(s)", p.Name, p.Mode, p.Pods.Budget, p.Pods.Warm, p.Manager.Replicas)
	if p.Manager.FailoverAt != nil {
		fmt.Fprintf(&b, ", leader killed at %s", p.Manager.FailoverAt.D())
	}
	last := 0.0
	if len(plan) > 0 {
		last = plan[len(plan)-1].At
	}
	fmt.Fprintf(&b, "\n%d arrivals over %s (last at %s), then up to %s to drain\n", len(plan), secs(p.LastArrival()), secs(last), p.Drain.D())
	tw := tabwriter.NewWriter(&b, 2, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "workspace\tguarantee\tweight\tquota\thold\tissues\tfollow-ups\tmean task\toffered pod-s/s")
	var work float64
	for _, w := range p.Expanded() {
		n := per[w.Name]
		pods := float64(n[0]+n[1]) * w.Task.Mean() / math.Max(p.LastArrival(), 1)
		work += pods
		fmt.Fprintf(tw, "%s\t%d\t%d\t%d\t%s\t%d\t%d\t%s\t%.2f\n", w.Name, w.Guarantee, w.Weight, p.QuotaOf(w), secs(p.HoldOf(w)), n[0], n[1], secs(w.Task.Mean()), pods)
	}
	tw.Flush()
	fmt.Fprintf(&b, "offered work %.1f pods on average against %d (x%.2f)\n", work, p.Pods.Budget, work/float64(p.Pods.Budget))
	fmt.Fprintf(&b, "expected ceiling: min(1 claim per %.0f s tick = %.2f/s, %d pods / %.0f s mean task = %.2f/s) = %.2f/s\n",
		p.dispatchInterval(), c.Tick, p.Pods.Budget, p.meanTask(), c.Pods, c.Expected)
	if s := p.Steps; s != nil {
		fmt.Fprintf(&b, "%d steps of %s from %s", s.Count, s.Every.D(), s.From.D())
		if s.Dimension != "" {
			fmt.Fprintf(&b, ", moving %s", s.Dimension)
		}
		b.WriteString("; offered per step:")
		for k := range s.Count {
			n := 0
			for _, a := range plan {
				if a.At >= p.StepStart(k) && a.At < p.StepStart(k+1) {
					n++
				}
			}
			fmt.Fprintf(&b, " %.2f/s", float64(n)/s.Every.S())
		}
		b.WriteString("\n")
	}
	return b.String()
}

// Settings are the run's settings as shell assignments for load.sh.
func Settings(p *Profile) string {
	q := func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
	failover := ""
	if p.Manager.FailoverAt != nil {
		failover = strconv.FormatFloat(p.Manager.FailoverAt.S(), 'f', -1, 64)
	}
	var env []string
	for k, v := range p.Manager.Env {
		env = append(env, q(k+"="+v))
	}
	sort.Strings(env)
	lines := []string{
		"LOAD_NAME=" + q(p.Name), "LOAD_PROFILE_MODE=" + q(p.Mode), "LOAD_SEED=" + strconv.FormatUint(p.Seed, 10),
		"LOAD_BUDGET=" + strconv.Itoa(p.Pods.Budget), "LOAD_WARM=" + strconv.Itoa(p.Pods.Warm),
		"LOAD_START=" + q(p.Pods.Start.D().String()), "LOAD_HOLD=" + q(p.Pods.HoldTimeout.D().String()),
		"LOAD_QUOTA=" + strconv.Itoa(p.Pods.Quota), "LOAD_REPLICAS=" + strconv.Itoa(p.Manager.Replicas),
		"LOAD_FAILOVER_AT=" + q(failover), "LOAD_SYNC=" + q(p.Manager.Sync.D().String()),
		"LOAD_RECONCILE=" + q(p.Manager.Reconcile.D().String()),
		"LOAD_MANAGER_ENV=(" + strings.Join(env, " ") + ")",
	}
	return strings.Join(lines, "\n") + "\n"
}

func report(args []string) error {
	fs := newFlags("report")
	path := fs.String("profile", "", "profile file")
	state := fs.String("state", "", "the run's state directory")
	out := fs.String("out", "", "where the report goes (default: the state directory)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	p, err := LoadProfile(*path)
	if err != nil {
		return err
	}
	if *out == "" {
		*out = *state
	}
	h, err := LoadHistory(p, *state)
	if err != nil {
		return err
	}
	v := Check(h)
	if err := writeJSON(filepath.Join(*out, "criteria.json"), v); err != nil {
		return err
	}
	f, err := os.Create(filepath.Join(*out, "report.html"))
	if err != nil {
		return err
	}
	if err := Report(h, v, f); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	summary := Summary(v)
	if err := os.WriteFile(filepath.Join(*out, "criteria.txt"), []byte(summary), 0o644); err != nil {
		return err
	}
	fmt.Print(summary)
	fmt.Printf("report: %s\n", filepath.Join(*out, "report.html"))
	if !v.Pass {
		return errFailed
	}
	return nil
}

// Summary is the criteria as a plain table.
func Summary(v Verdict) string {
	var b strings.Builder
	tw := tabwriter.NewWriter(&b, 2, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "RESULT\tCRITERION\tEXPECTED\tMEASURED")
	for _, c := range v.Criteria {
		r := map[bool]string{true: "pass", false: "FAIL"}[c.Pass]
		if c.Info {
			r = "info"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", r, c.Name, c.Expected, c.Measured)
	}
	tw.Flush()
	for _, w := range v.Waits {
		fmt.Fprintf(&b, "waits %s: %d tasks; queued->claimed p50 %s p95 %s p99 %s max %s; queued->started p95 %s max %s\n",
			w.WS, w.Tasks, secs(w.ClaimP50), secs(w.ClaimP95), secs(w.ClaimP99), secs(w.ClaimMax), secs(w.StartP95), secs(w.StartMax))
	}
	for _, s := range v.Steps {
		fmt.Fprintf(&b, "step %d: %d ws, offered %.2f/s claimed %.2f/s completed %.2f/s, wait p95 %s, queue %.1f (tasks say %.1f, rise %.1f), tick %s ms (worst %s), cpu %.0f%%, rss %.0f MiB, little %s %s\n",
			s.K, s.Workspaces, s.Offered, s.Claimed, s.Completed, secs(s.WaitP95), s.QueueMean, s.QueueTasks, s.QueueRise, trimNum(1000*s.TickMean), trimNum(1000*s.TickMax),
			s.CPUPct, s.RSSMiB, map[bool]string{true: "ok", false: "off"}[s.LittleOK], s.Past)
	}
	fmt.Fprintf(&b, "verdict: %s\n", map[bool]string{true: "PASS", false: "FAIL"}[v.Pass])
	return b.String()
}
