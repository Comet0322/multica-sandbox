package main

import (
	"fmt"
	"html/template"
	"io"
	"math"
	"sort"
	"strings"
	"time"
)

// group is a set of workspaces drawn as one series: a workspace, or all the
// copies of one spec.
type group struct {
	Name  string
	Slot  int
	Names map[string]bool
	Copy  bool
}

// groups assigns colour slots in profile order; past eight, the rest fold
// into "other".
func groups(h *History) []group {
	var out []group
	idx := map[string]int{}
	for _, w := range h.WS {
		key := w.Name
		if w.CopyOf != "" {
			key = w.CopyOf
		}
		i, ok := idx[key]
		if !ok {
			if len(out) == 8 {
				out[7].Name = "other"
				i = 7
			} else {
				i = len(out)
				out = append(out, group{Name: key, Slot: i + 1, Names: map[string]bool{}})
			}
			idx[key] = i
		}
		out[i].Names[w.Name] = true
		out[i].Copy = out[i].Copy || w.CopyOf != ""
	}
	return out
}

type page struct {
	Title, Profile, Description, Mode, Started string
	Duration                                   string
	Pass                                       bool
	Criteria                                   []Criterion
	Waits                                      []WaitStats
	Steps                                      []StepStats
	Counts                                     map[string]int
	Charts                                     []template.HTML
	Panels                                     []template.HTML
	Cumulative                                 []template.HTML
	StepCharts                                 []template.HTML
	Notes                                      []string
	SeriesCSS                                  template.CSS
}

// seriesCSS colours each series slot from its CSS variable.
func seriesCSS() template.CSS {
	var b strings.Builder
	for i := range 9 {
		fmt.Fprintf(&b, ".line.s%[1]d{stroke:var(--series-%[1]d)}.sw.s%[1]d.dashed{border-color:var(--series-%[1]d)}"+
			".area.s%[1]d,.dot.s%[1]d{fill:var(--series-%[1]d)}.sw.s%[1]d{background:var(--series-%[1]d)}\n", i)
	}
	return template.CSS(b.String())
}

// Report writes the HTML report.
func Report(h *History, v Verdict, w io.Writer) error {
	gs := groups(h)
	var good []Sample
	for _, s := range h.Samples {
		if s.OK {
			good = append(good, s)
		}
	}
	xs := make([]float64, len(good))
	for i, s := range good {
		xs[i] = s.T
	}
	sum := func(g group, f func(WSample) int) []float64 {
		ys := make([]float64, len(good))
		for i, s := range good {
			for name, ws := range s.WS {
				if g.Names[name] {
					ys[i] += float64(f(ws))
				}
			}
		}
		return ys
	}
	var bands []Band
	for _, ph := range h.P.Phases {
		bands = append(bands, Band{From: ph.From.S(), Until: ph.Until.S(), Label: ph.Name})
	}
	for i := 1; i < len(good); i++ {
		if good[i].T-good[i-1].T > 2.5*h.P.Sample.S() {
			bands = append(bands, Band{From: good[i-1].T, Until: good[i].T, Gap: true,
				Label: fmt.Sprintf("no inventory for %.0f s (no leader answered)", good[i].T-good[i-1].T)})
		}
	}
	var marks []Mark
	for _, e := range h.Events {
		switch e.Ev {
		case "kill":
			marks = append(marks, Mark{X: e.T, Label: "leader " + e.Replica + " killed"})
		case "leading":
			marks = append(marks, Mark{X: e.T, Label: fmt.Sprintf("%s leads (+%.0f s)", e.Replica, e.GapS)})
		}
	}
	pg := page{Title: "Load: " + h.P.Name, Profile: h.P.Name, Description: h.P.Description, Mode: h.P.Mode,
		Started: time.Unix(int64(h.Run.T0), 0).UTC().Format(time.RFC3339), Duration: secs(h.Run.End - h.Run.T0),
		Pass: v.Pass, Criteria: v.Criteria, Waits: v.Waits, Steps: v.Steps, Counts: v.Counts, Notes: v.Notes,
		SeriesCSS: seriesCSS()}

	occ := Chart{ID: "occupied", Title: "Pods occupied per workspace (running, held, idle), stacked", XLabel: "time since start (m:ss)",
		YLabel: "pods", Stacked: true, Bands: bands, Marks: marks, XFmt: "time",
		HLines: []HLine{{Y: float64(h.P.Pods.Budget), Label: fmt.Sprintf("budget %d", h.P.Pods.Budget)}}}
	queue := Chart{ID: "queued", Title: "Tasks queued in Multica per workspace", XLabel: "time since start (m:ss)", YLabel: "tasks",
		Bands: bands, Marks: marks, XFmt: "time"}
	for _, g := range gs {
		occ.Series = append(occ.Series, Series{Name: g.Name, X: xs, Y: sum(g, func(w WSample) int { return w.Occ }), Slot: g.Slot})
		queue.Series = append(queue.Series, Series{Name: g.Name, X: xs, Y: sum(g, func(w WSample) int { return w.Queued }), Slot: g.Slot})
	}
	pg.Charts = append(pg.Charts, occ.SVG(), queue.SVG())

	// Occupied against the calculator's entitlement and the manager's own
	// target, per workspace.
	ent := map[string]EntitledSeries{}
	for _, e := range v.Entitled {
		ent[e.WS] = e
	}
	for _, g := range gs {
		if g.Copy || len(g.Names) != 1 {
			continue
		}
		e := ent[g.Name]
		c := Chart{ID: "share-" + g.Name, Title: "Workspace " + g.Name + ": occupied vs entitled", XLabel: "time since start (m:ss)",
			YLabel: "pods", W: 440, H: 220, Bands: bands, Marks: marks, XFmt: "time",
			Series: []Series{
				{Name: "occupied", X: xs, Y: sum(g, func(w WSample) int { return w.Occ }), Slot: g.Slot},
				{Name: "calculator", X: e.T, Y: e.E, Slot: 0, Dashed: true},
				{Name: "manager target", X: xs, Y: sum(g, func(w WSample) int { return w.Target }), Slot: 0},
			}}
		pg.Panels = append(pg.Panels, c.SVG())
	}

	// Cumulative arrived, claimed and ended, per workspace group.
	for _, g := range gs {
		var arr, clm, end []float64
		for _, t := range h.Tasks {
			if !g.Names[t.WS] {
				continue
			}
			arr = append(arr, t.Created)
			if !math.IsNaN(t.Claimed) {
				clm = append(clm, t.Claimed)
			}
			if !math.IsNaN(t.Ended) {
				end = append(end, t.Ended)
			}
		}
		c := Chart{ID: "cum-" + g.Name, Title: "Workspace " + g.Name + ": tasks queued, claimed, ended (cumulative)",
			XLabel: "time since start (m:ss)", YLabel: "tasks", W: 440, H: 220, Marks: marks, XFmt: "time",
			Series: []Series{cumulative("queued", arr, 1), cumulative("claimed", clm, 2), cumulative("ended", end, 3)}}
		pg.Cumulative = append(pg.Cumulative, c.SVG())
	}

	// Wait distribution (queued to claimed) per group, as a CDF.
	cdf := Chart{ID: "waits", Title: "Wait from queued to claimed: share of tasks within x", XLabel: "wait (s)", YLabel: "share of tasks"}
	for _, g := range gs {
		var ws []float64
		for _, t := range h.Tasks {
			if g.Names[t.WS] {
				ws = append(ws, t.WaitClaim())
			}
		}
		ws = finite(ws)
		sort.Float64s(ws)
		if len(ws) == 0 {
			continue
		}
		s := Series{Name: fmt.Sprintf("%s (n=%d)", g.Name, len(ws)), Slot: g.Slot}
		step := max(1, len(ws)/400)
		for i := 0; i < len(ws); i += step {
			s.X, s.Y = append(s.X, ws[i]), append(s.Y, float64(i+1)/float64(len(ws)))
		}
		s.X, s.Y = append(s.X, ws[len(ws)-1]), append(s.Y, 1)
		cdf.Series = append(cdf.Series, s)
	}
	pg.Charts = append(pg.Charts, cdf.SVG())

	if len(v.Steps) > 0 {
		pg.StepCharts = stepCharts(h, v)
	}
	return pageTmpl.Execute(w, pg)
}

func cumulative(name string, ts []float64, slot int) Series {
	sort.Float64s(ts)
	s := Series{Name: fmt.Sprintf("%s (%d)", name, len(ts)), Slot: slot}
	for i, t := range ts {
		s.X, s.Y = append(s.X, t), append(s.Y, float64(i+1))
	}
	return s
}

func stepCharts(h *History, v Verdict) []template.HTML {
	dim := "step"
	if h.P.Steps.Dimension != "" {
		dim = "step (" + h.P.Steps.Dimension + ")"
	}
	var x []float64
	col := func(f func(StepStats) float64) []float64 {
		out := make([]float64, len(v.Steps))
		for i, st := range v.Steps {
			out[i] = f(st)
		}
		return out
	}
	x = col(func(s StepStats) float64 { return float64(s.K) })
	var marks []Mark
	if v.Knee != nil {
		marks = append(marks, Mark{X: float64(v.Knee.Step), Label: "knee"})
	}
	zero := 0.0
	charts := []Chart{
		{ID: "rate", Title: "Throughput per step: offered, claimed and completed (tasks/s)", YLabel: "tasks/s",
			Series: []Series{
				{Name: "offered", X: x, Y: col(func(s StepStats) float64 { return s.Offered }), Slot: 1},
				{Name: "claimed", X: x, Y: col(func(s StepStats) float64 { return s.Claimed }), Slot: 2},
				{Name: "completed", X: x, Y: col(func(s StepStats) float64 { return s.Completed }), Slot: 3},
			},
			HLines: []HLine{{Y: v.Ceiling.Expected, Label: fmt.Sprintf("expected ceiling %.2f/s", v.Ceiling.Expected)}}},
		{ID: "wait", Title: "Wait from queued to claimed per step (s)", YLabel: "seconds",
			Series: []Series{
				{Name: "p50", X: x, Y: col(func(s StepStats) float64 { return s.WaitP50 }), Slot: 1},
				{Name: "p95", X: x, Y: col(func(s StepStats) float64 { return s.WaitP95 }), Slot: 2},
				{Name: "p99", X: x, Y: col(func(s StepStats) float64 { return s.WaitP99 }), Slot: 3},
			}},
		{ID: "tick", Title: "Dispatch tick and its calls per step (ms)", YLabel: "ms",
			Series: []Series{
				{Name: "tick mean", X: x, Y: col(func(s StepStats) float64 { return 1000 * s.TickMean }), Slot: 1},
				{Name: "tick, worst second", X: x, Y: col(func(s StepStats) float64 { return 1000 * s.TickMax }), Slot: 2},
				{Name: "pending read mean", X: x, Y: col(func(s StepStats) float64 { return 1000 * s.Pending }), Slot: 3},
				{Name: "record write mean", X: x, Y: col(func(s StepStats) float64 { return 1000 * s.Write }), Slot: 4},
			},
			HLines: []HLine{{Y: 1000 * h.P.dispatchInterval(), Label: "tick interval"}}},
		{ID: "cpu", Title: "Managers' CPU per step (% of one core, both replicas)", YLabel: "% CPU",
			Series: []Series{{Name: "CPU", X: x, Y: col(func(s StepStats) float64 { return s.CPUPct }), Slot: 1}}},
		{ID: "rss", Title: "Largest manager RSS per step (MiB)", YLabel: "MiB",
			Series: []Series{{Name: "RSS", X: x, Y: col(func(s StepStats) float64 { return s.RSSMiB }), Slot: 1}}},
		{ID: "lat", Title: "Latency per step, p95 (ms): Multica issue create, admin inventory", YLabel: "ms",
			Series: []Series{
				{Name: "Multica API", X: x, Y: col(func(s StepStats) float64 { return s.APIP95 }), Slot: 1},
				{Name: "inventory", X: x, Y: col(func(s StepStats) float64 { return s.InvP95 }), Slot: 2},
			}},
	}
	var out []template.HTML
	for _, c := range charts {
		c.XLabel, c.Marks, c.YMin, c.W, c.H = dim, marks, &zero, 440, 240
		out = append(out, c.SVG())
	}
	return out
}

var pageTmpl = template.Must(template.New("page").Funcs(template.FuncMap{
	"secs": secs, "num": trimNum,
	"pct": func(f float64) string { return fmt.Sprintf("%.0f%%", 100*f) },
	"ms":  func(f float64) string { return trimNum(1000 * f) },
}).Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Title}}</title>
<style>
:root{color-scheme:light;--surface:#fcfcfb;--panel:#ffffff;--ink:#0b0b0b;--ink2:#52514e;--muted:#8a8984;--grid:#e6e5e1;--band:#f1f0ec;--gap:#f6d9d4;
--series-0:#7c7b76;--series-1:#2a78d6;--series-2:#eb6834;--series-3:#1baf7a;--series-4:#eda100;--series-5:#e87ba4;--series-6:#008300;--series-7:#6250d6;--series-8:#e34948;
--good:#0f7b3d;--bad:#c4302b}
@media (prefers-color-scheme:dark){:root:not([data-theme="light"]){color-scheme:dark;--surface:#1a1a19;--panel:#222221;--ink:#f0efec;--ink2:#c3c2b7;--muted:#8f8e86;--grid:#34332f;--band:#262624;--gap:#4a2622;
--series-0:#a3a29a;--series-1:#3987e5;--series-2:#d95926;--series-3:#199e70;--series-4:#c98500;--series-5:#d55181;--series-6:#0ca30c;--series-7:#9085e9;--series-8:#e66767;--good:#3fbf73;--bad:#f06a63}}
:root[data-theme="dark"]{color-scheme:dark;--surface:#1a1a19;--panel:#222221;--ink:#f0efec;--ink2:#c3c2b7;--muted:#8f8e86;--grid:#34332f;--band:#262624;--gap:#4a2622;
--series-0:#a3a29a;--series-1:#3987e5;--series-2:#d95926;--series-3:#199e70;--series-4:#c98500;--series-5:#d55181;--series-6:#0ca30c;--series-7:#9085e9;--series-8:#e66767;--good:#3fbf73;--bad:#f06a63}
body{margin:0;background:var(--surface);color:var(--ink);font:14px/1.45 system-ui,-apple-system,"Segoe UI",sans-serif}
main{max-width:1180px;margin:0 auto;padding:20px 16px 48px}
h1{font-size:22px;margin:0 0 4px}h2{font-size:17px;margin:28px 0 8px}
.meta{color:var(--ink2);margin:0 0 12px}
.verdict{display:inline-block;font-weight:600;padding:2px 10px;border-radius:4px;border:1px solid currentColor}
.pass{color:var(--good)}.fail{color:var(--bad)}
table{border-collapse:collapse;width:100%;font-size:13px;background:var(--panel)}
th,td{text-align:left;padding:6px 8px;border-bottom:1px solid var(--grid);vertical-align:top}
th{color:var(--ink2);font-weight:600}td.num{text-align:right;font-variant-numeric:tabular-nums;white-space:nowrap}
.scroll{overflow-x:auto}
.grid2{display:grid;grid-template-columns:repeat(auto-fit,minmax(420px,1fr));gap:12px}
@media (max-width:600px){.grid2{grid-template-columns:1fr}}
figure.chart{margin:0 0 12px;background:var(--panel);border:1px solid var(--grid);border-radius:6px;padding:8px 10px;position:relative}
figcaption{font-weight:600;font-size:13px;margin-bottom:4px}
svg{width:100%;height:auto;display:block}
.grid{stroke:var(--grid);stroke-width:1}.axis{stroke:var(--muted);stroke-width:1}
.tick,.axislabel,.bandlabel,.marklabel,.reflabel{fill:var(--ink2);font-size:11px}
.band{fill:var(--band)}.gap{fill:var(--gap)}
.mark{stroke:var(--ink2);stroke-width:1;stroke-dasharray:3 3}.ref{stroke:var(--ink2);stroke-width:1;stroke-dasharray:6 3}
.cross{stroke:var(--muted);stroke-width:1}
.line{fill:none;stroke-width:2;stroke-linejoin:round}
.area{stroke:var(--surface);stroke-width:1}
{{.SeriesCSS}}
.dot{stroke:var(--panel);stroke-width:2}
.legend{display:flex;flex-wrap:wrap;gap:4px 14px;font-size:12px;color:var(--ink2);margin-top:4px}
.sw{display:inline-block;width:12px;height:12px;border-radius:2px;margin-right:5px;vertical-align:-1px}
.sw.dashed{background:none!important;border-top:2px dashed;height:0;width:14px;border-radius:0;vertical-align:3px}
.tip{position:absolute;pointer-events:none;background:var(--panel);color:var(--ink);border:1px solid var(--grid);border-radius:4px;padding:6px 8px;font-size:12px;box-shadow:0 2px 8px rgba(0,0,0,.15);white-space:nowrap;z-index:2}
.tip i{display:inline-block;width:8px;height:8px;border-radius:2px;margin-right:4px}
.empty{color:var(--muted)}
code{font-size:12px}
</style></head><body><main>
<h1>{{.Title}}</h1>
<p class="meta">{{.Description}}</p>
<p class="meta">Mode {{.Mode}}; started {{.Started}}; ran {{.Duration}}.
{{with .Counts}}{{index . "issues"}} issues, {{index . "follow_ups"}} follow-ups, {{index . "tasks"}} tasks, {{index . "completed"}} completed.{{end}}
Verdict: {{if .Pass}}<span class="verdict pass">PASS</span>{{else}}<span class="verdict fail">FAIL</span>{{end}}</p>

<h2>Criteria</h2>
<div class="scroll"><table><thead><tr><th>Criterion</th><th>Kind</th><th>Expected</th><th>Measured</th><th>Result</th></tr></thead><tbody>
{{range .Criteria}}<tr><td>{{.Name}}</td><td>{{if .Info}}reported{{else if .Hard}}hard rule{{else}}bound{{end}}</td><td>{{.Expected}}</td><td>{{.Measured}}</td>
<td>{{if .Info}}<span>info</span>{{else if .Pass}}<span class="pass">pass</span>{{else}}<span class="fail">FAIL</span>{{end}}</td></tr>
{{end}}</tbody></table></div>

<h2>Pods and queues over time</h2>
{{range .Charts}}{{.}}{{end}}

{{if .Panels}}<h2>Occupied vs entitled, per workspace</h2>
<p class="meta">The calculator is the fair share from the documented rules (guarantees kept, the rest by weight among workspaces with work waiting, capped by quota), written apart from the manager's policy; "manager target" is the manager's own target_pods.</p>
<div class="grid2">{{range .Panels}}{{.}}{{end}}</div>{{end}}

<h2>Queued, claimed and ended, cumulative</h2>
<div class="grid2">{{range .Cumulative}}{{.}}{{end}}</div>

<h2>Waits per workspace</h2>
<div class="scroll"><table><thead><tr><th>Workspace</th><th>Tasks</th><th>Claimed</th><th>Claim p50</th><th>p95</th><th>p99</th><th>max</th><th>Start p50</th><th>p95</th><th>p99</th><th>max</th></tr></thead><tbody>
{{range .Waits}}<tr><td>{{.WS}}</td><td class="num">{{.Tasks}}</td><td class="num">{{.Claimed}}</td><td class="num">{{secs .ClaimP50}}</td><td class="num">{{secs .ClaimP95}}</td><td class="num">{{secs .ClaimP99}}</td><td class="num">{{secs .ClaimMax}}</td>
<td class="num">{{secs .StartP50}}</td><td class="num">{{secs .StartP95}}</td><td class="num">{{secs .StartP99}}</td><td class="num">{{secs .StartMax}}</td></tr>{{end}}
</tbody></table></div>
<p class="meta">Claim: from the time Multica queued the task to the manager's claim (dispatch record). Start: to Multica's started_at (the pod's start report). Exact nearest-rank percentiles.</p>

{{if .Steps}}<h2>Stress ramp</h2>
<div class="grid2">{{range .StepCharts}}{{.}}{{end}}</div>
<div class="scroll"><table><thead><tr><th>Step</th><th>From</th><th>Workspaces</th><th>Offered/s</th><th>Claimed/s</th><th>Completed/s</th><th>Wait p50</th><th>p95</th><th>p99</th><th>Queue mean</th><th>Queue rise</th><th>Little</th><th>Tick ms</th><th>Tick worst ms</th><th>Pending ms</th><th>Claim ms</th><th>Write ms</th><th>CPU %</th><th>RSS MiB</th><th>Past the knee</th></tr></thead><tbody>
{{range .Steps}}<tr><td class="num">{{.K}}</td><td class="num">{{secs .From}}</td><td class="num">{{.Workspaces}}</td><td class="num">{{num .Offered}}</td><td class="num">{{num .Claimed}}</td><td class="num">{{num .Completed}}</td>
<td class="num">{{secs .WaitP50}}</td><td class="num">{{secs .WaitP95}}</td><td class="num">{{secs .WaitP99}}</td><td class="num">{{num .QueueMean}}</td><td class="num">{{num .QueueRise}}</td>
<td class="num">{{if .LittleOK}}ok{{else}}off {{pct .Little}}{{end}}</td><td class="num">{{ms .TickMean}}</td><td class="num">{{ms .TickMax}}</td><td class="num">{{ms .Pending}}</td><td class="num">{{ms .Claim}}</td><td class="num">{{ms .Write}}</td>
<td class="num">{{num .CPUPct}}</td><td class="num">{{num .RSSMiB}}</td><td>{{.Past}}</td></tr>{{end}}
</tbody></table></div>{{end}}
{{range .Notes}}<p class="meta">{{.}}</p>{{end}}
</main>
<script>
(function(){
  function fx(kind,v){if(kind!=="time")return (+v.toFixed(3)).toString();var s=Math.round(v),g=s<0?"-":"";s=Math.abs(s);return g+Math.floor(s/60)+":"+String(s%60).padStart(2,"0");}
  document.querySelectorAll("svg[data-chart]").forEach(function(svg){
    var d=JSON.parse(svg.getAttribute("data-chart")),fig=svg.parentNode,tip=document.createElement("div"),cross=svg.querySelector(".cross");
    tip.className="tip";tip.style.display="none";fig.appendChild(tip);
    svg.addEventListener("mousemove",function(ev){
      var r=svg.getBoundingClientRect(),vb=svg.viewBox.baseVal,px=(ev.clientX-r.left)*vb.width/r.width;
      if(px<d.l||px>d.l+d.w){tip.style.display="none";cross.setAttribute("visibility","hidden");return;}
      var x=d.x0+(px-d.l)/d.w*(d.x1-d.x0),rows=[];
      d.series.forEach(function(s){var b=-1,bd=Infinity;for(var i=0;i<s.x.length;i++){var dd=Math.abs(s.x[i]-x);if(dd<bd&&s.y[i]!==null){bd=dd;b=i;}}
        if(b>=0)rows.push('<div><i style="background:var(--series-'+s.s+')"></i>'+s.n.replace(/</g,"&lt;")+": "+(+s.y[b].toFixed(3))+"</div>");});
      cross.setAttribute("x1",px);cross.setAttribute("x2",px);cross.setAttribute("visibility","visible");
      tip.innerHTML="<div><b>"+fx(d.xfmt,x)+"</b></div>"+rows.join("");tip.style.display="block";
      var fr=fig.getBoundingClientRect(),left=ev.clientX-fr.left+12;if(left+tip.offsetWidth>fr.width)left=ev.clientX-fr.left-tip.offsetWidth-12;
      tip.style.left=Math.max(0,left)+"px";tip.style.top=(ev.clientY-fr.top+12)+"px";});
    svg.addEventListener("mouseleave",function(){tip.style.display="none";cross.setAttribute("visibility","hidden");});
  });
})();
</script>
</body></html>
`))
