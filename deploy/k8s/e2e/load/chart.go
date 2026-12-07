package main

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// A small SVG line and stacked-area chart: one y axis, recessive grid, 2px
// lines, colours by series slot (CSS variables, so the page's light and dark
// themes apply), a legend, and the series as JSON for the page's hover
// layer.

// Series is one line, or one layer of a stack.
type Series struct {
	Name string
	X, Y []float64
	// Slot is the categorical colour, 1 to 8; 0 is the neutral ink.
	Slot   int
	Dashed bool
}

// Band shades a stretch of x: a phase or a gap in the samples.
type Band struct {
	From, Until float64
	Label       string
	Gap         bool
}

// Mark is a vertical line at x: an event.
type Mark struct {
	X     float64
	Label string
}

// HLine is a horizontal reference line.
type HLine struct {
	Y     float64
	Label string
}

// Chart is one chart.
type Chart struct {
	ID, Title, XLabel, YLabel string
	W, H                      int
	Series                    []Series
	Stacked                   bool
	Bands                     []Band
	Marks                     []Mark
	HLines                    []HLine
	// XFmt formats x for ticks and the tooltip: "time" (seconds as m:ss)
	// or "" (a number).
	XFmt string
	YMin *float64
}

const padL, padR, padT, padB = 52, 16, 12, 34

// niceTicks are about n round tick values covering [lo, hi].
func niceTicks(lo, hi float64, n int) []float64 {
	if hi <= lo {
		hi = lo + 1
	}
	raw := (hi - lo) / float64(n)
	mag := math.Pow(10, math.Floor(math.Log10(raw)))
	step := mag
	for _, m := range []float64{1, 2, 2.5, 5, 10} {
		if m*mag >= raw {
			step = m * mag
			break
		}
	}
	var out []float64
	for v := math.Ceil(lo/step) * step; v <= hi+step*1e-9; v += step {
		out = append(out, v)
	}
	return out
}

func fmtX(kind string, v float64) string {
	if kind == "time" {
		s := int(math.Round(v))
		sign := ""
		if s < 0 {
			sign, s = "-", -s
		}
		return fmt.Sprintf("%s%d:%02d", sign, s/60, s%60)
	}
	return trimNum(v)
}

func trimNum(v float64) string {
	switch {
	case math.IsNaN(v):
		return "n/a"
	case math.Abs(v) >= 100 || v == math.Trunc(v):
		return fmt.Sprintf("%.0f", v)
	case math.Abs(v) >= 1:
		return fmt.Sprintf("%.1f", v)
	default:
		return fmt.Sprintf("%.3g", v)
	}
}

// The chart as data for the "chart" template: every number already
// formatted, so the template only places it.
type chartView struct {
	ID, Title, Data string
	Empty           bool
	W, H            int
	Bands           []bandView
	YTicks          []ruled
	XTicks          []svgText
	Axis            svgLine
	XLabel          svgText
	YLabel          svgText // Y is the translate's y; the label is rotated
	Paths           []pathView
	Refs, Marks     []ruled
	Cross           svgLine
	Legend          []Series
}

type svgLine struct{ X1, X2, Y1, Y2 string }

type svgText struct{ X, Y, Text string }

// ruled is a line and its label: a grid tick, a reference line, an event.
type ruled struct {
	Line svgLine
	Text svgText
}

type bandView struct {
	Class, X, Y, W, H, Title string
	Label                    *svgText
}

// pathView is a stacked area or a line, with its dots when it has few points.
type pathView struct {
	Class  string
	Slot   int
	D      string
	Dashed bool
	Dots   [][2]string
}

func f1(v float64) string { return fmt.Sprintf("%.1f", v) }

// view lays the chart out.
func (c Chart) view() chartView {
	if c.W == 0 {
		c.W = 900
	}
	if c.H == 0 {
		c.H = 260
	}
	xmin, xmax := math.Inf(1), math.Inf(-1)
	ymin, ymax := 0.0, math.Inf(-1)
	if c.YMin != nil {
		ymin = *c.YMin
	}
	ys := c.Series
	if c.Stacked {
		ys = stack(c.Series)
	}
	for _, s := range ys {
		for i, x := range s.X {
			if math.IsNaN(s.Y[i]) {
				continue
			}
			xmin, xmax = math.Min(xmin, x), math.Max(xmax, x)
			ymax = math.Max(ymax, s.Y[i])
			if c.YMin == nil {
				ymin = math.Min(ymin, s.Y[i])
			}
		}
	}
	for _, h := range c.HLines {
		ymax = math.Max(ymax, h.Y)
	}
	v := chartView{ID: c.ID, Title: c.Title, W: c.W, H: c.H, Legend: c.Series}
	if math.IsInf(xmin, 1) {
		v.Empty = true
		return v
	}
	if ymax <= ymin {
		ymax = ymin + 1
	}
	ymax *= 1.05
	if xmax == xmin {
		xmax = xmin + 1
	}
	pw, ph := float64(c.W-padL-padR), float64(c.H-padT-padB)
	sx := func(x float64) float64 { return padL + (x-xmin)/(xmax-xmin)*pw }
	sy := func(y float64) float64 { return padT + ph - (y-ymin)/(ymax-ymin)*ph }
	top, bottom, left, right := strconv.Itoa(padT), f1(padT+ph), strconv.Itoa(padL), f1(padL+pw)

	data := map[string]any{"xfmt": c.XFmt, "x0": xmin, "x1": xmax, "l": padL, "w": pw}
	var js []map[string]any
	for _, s := range c.Series {
		js = append(js, map[string]any{"n": s.Name, "s": s.Slot, "x": round3(s.X), "y": round3(s.Y)})
	}
	data["series"] = js
	raw, _ := json.Marshal(data)
	v.Data = string(raw)

	for _, bd := range c.Bands {
		x0, x1 := sx(math.Max(bd.From, xmin)), sx(math.Min(bd.Until, xmax))
		if x1 <= x0 {
			continue
		}
		b := bandView{Class: "band", X: f1(x0), Y: top, W: f1(x1 - x0), H: f1(ph), Title: bd.Label}
		if bd.Gap {
			b.Class = "gap"
		} else if bd.Label != "" {
			b.Label = &svgText{X: f1(x0 + 3), Y: strconv.Itoa(padT + 10), Text: bd.Label}
		}
		v.Bands = append(v.Bands, b)
	}
	for _, t := range niceTicks(ymin, ymax, 5) {
		y := sy(t)
		v.YTicks = append(v.YTicks, ruled{svgLine{left, right, f1(y), f1(y)}, svgText{strconv.Itoa(padL - 6), f1(y + 4), trimNum(t)}})
	}
	for _, t := range niceTicks(xmin, xmax, 8) {
		v.XTicks = append(v.XTicks, svgText{f1(sx(t)), f1(padT + ph + 16), fmtX(c.XFmt, t)})
	}
	v.Axis = svgLine{left, right, bottom, bottom}
	v.XLabel = svgText{f1(padL + pw/2), strconv.Itoa(c.H - 2), c.XLabel}
	v.YLabel = svgText{"12", f1(padT + ph/2), c.YLabel}

	if c.Stacked {
		for i := len(ys) - 1; i >= 0; i-- {
			s, below := ys[i], []float64(nil)
			if i > 0 {
				below = ys[i-1].Y
			}
			var path strings.Builder
			for j := range s.X {
				fmt.Fprintf(&path, "%s%.1f %.1f ", map[bool]string{true: "M", false: "L"}[j == 0], sx(s.X[j]), sy(s.Y[j]))
			}
			for j := len(s.X) - 1; j >= 0; j-- {
				lo := ymin
				if below != nil {
					lo = below[j]
				}
				fmt.Fprintf(&path, "L%.1f %.1f ", sx(s.X[j]), sy(lo))
			}
			v.Paths = append(v.Paths, pathView{Class: "area", Slot: s.Slot, D: path.String() + "Z"})
		}
	} else {
		for _, s := range ys {
			var path strings.Builder
			pen := false
			for j := range s.X {
				if math.IsNaN(s.Y[j]) {
					pen = false
					continue
				}
				fmt.Fprintf(&path, "%s%.1f %.1f ", map[bool]string{true: "L", false: "M"}[pen], sx(s.X[j]), sy(s.Y[j]))
				pen = true
			}
			p := pathView{Class: "line", Slot: s.Slot, D: path.String(), Dashed: s.Dashed}
			if len(s.X) <= 12 {
				for j := range s.X {
					if !math.IsNaN(s.Y[j]) {
						p.Dots = append(p.Dots, [2]string{f1(sx(s.X[j])), f1(sy(s.Y[j]))})
					}
				}
			}
			v.Paths = append(v.Paths, p)
		}
	}
	for _, h := range c.HLines {
		y := sy(h.Y)
		v.Refs = append(v.Refs, ruled{svgLine{left, right, f1(y), f1(y)}, svgText{f1(padL + pw - 4), f1(y - 4), h.Label}})
	}
	for i, m := range c.Marks {
		if m.X < xmin || m.X > xmax {
			continue
		}
		// Labels step down in turn: events often come seconds apart.
		x := sx(m.X)
		v.Marks = append(v.Marks, ruled{svgLine{f1(x), f1(x), top, bottom}, svgText{f1(x + 3), strconv.Itoa(padT + 24 + 14*(i%3)), m.Label}})
	}
	v.Cross = svgLine{"0", "0", top, bottom}
	return v
}

// chartTmpl draws a chartView; the page template includes it.
const chartTmpl = `{{define "chart"}}{{if .Empty}}<p class="empty">{{.Title}}: no data</p>{{else -}}
<figure class="chart" id="{{.ID}}"><figcaption>{{.Title}}</figcaption><svg viewBox="0 0 {{.W}} {{.H}}" role="img" aria-label="{{.Title}}" data-chart='{{.Data}}'>
{{- range .Bands}}<rect class="{{.Class}}" x="{{.X}}" y="{{.Y}}" width="{{.W}}" height="{{.H}}"><title>{{.Title}}</title></rect>
{{- with .Label}}<text class="bandlabel" x="{{.X}}" y="{{.Y}}">{{.Text}}</text>{{end}}{{end}}
{{- range .YTicks}}<line class="grid" x1="{{.Line.X1}}" x2="{{.Line.X2}}" y1="{{.Line.Y1}}" y2="{{.Line.Y2}}"/><text class="tick" x="{{.Text.X}}" y="{{.Text.Y}}" text-anchor="end">{{.Text.Text}}</text>{{end}}
{{- range .XTicks}}<text class="tick" x="{{.X}}" y="{{.Y}}" text-anchor="middle">{{.Text}}</text>{{end}}
{{- with .Axis}}<line class="axis" x1="{{.X1}}" x2="{{.X2}}" y1="{{.Y1}}" y2="{{.Y2}}"/>{{end}}
{{- with .XLabel}}<text class="axislabel" x="{{.X}}" y="{{.Y}}" text-anchor="middle">{{.Text}}</text>{{end}}
{{- with .YLabel}}<text class="axislabel" transform="translate({{.X}} {{.Y}}) rotate(-90)" text-anchor="middle">{{.Text}}</text>{{end}}
{{- range .Paths}}<path class="{{.Class}} s{{.Slot}}" d="{{.D}}"{{if .Dashed}} stroke-dasharray="5 4"{{end}}/>
{{- $slot := .Slot}}{{range .Dots}}<circle class="dot s{{$slot}}" cx="{{index . 0}}" cy="{{index . 1}}" r="4"/>{{end}}{{end}}
{{- range .Refs}}<line class="ref" x1="{{.Line.X1}}" x2="{{.Line.X2}}" y1="{{.Line.Y1}}" y2="{{.Line.Y2}}"/><text class="reflabel" x="{{.Text.X}}" y="{{.Text.Y}}" text-anchor="end">{{.Text.Text}}</text>{{end}}
{{- range .Marks}}<line class="mark" x1="{{.Line.X1}}" x2="{{.Line.X2}}" y1="{{.Line.Y1}}" y2="{{.Line.Y2}}"/><text class="marklabel" x="{{.Text.X}}" y="{{.Text.Y}}">{{.Text.Text}}</text>{{end}}
{{- with .Cross}}<line class="cross" x1="{{.X1}}" x2="{{.X2}}" y1="{{.Y1}}" y2="{{.Y2}}" visibility="hidden"/>{{end -}}
</svg><div class="legend">{{range .Legend}}<span><i class="sw s{{.Slot}}{{if .Dashed}} dashed{{end}}"></i>{{.Name}}</span>{{end}}</div></figure>{{end}}{{end}}`

// stack turns layers into cumulative tops; the layers share X.
func stack(ss []Series) []Series {
	out := make([]Series, len(ss))
	for i, s := range ss {
		out[i] = Series{Name: s.Name, X: s.X, Slot: s.Slot, Y: make([]float64, len(s.Y))}
		for j, y := range s.Y {
			if math.IsNaN(y) {
				y = 0
			}
			out[i].Y[j] = y
			if i > 0 {
				out[i].Y[j] += out[i-1].Y[j]
			}
		}
	}
	return out
}

func round3(xs []float64) []any {
	out := make([]any, len(xs))
	for i, x := range xs {
		if math.IsNaN(x) || math.IsInf(x, 0) {
			out[i] = nil
		} else {
			out[i] = math.Round(x*1000) / 1000
		}
	}
	return out
}
