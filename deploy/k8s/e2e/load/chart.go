package main

import (
	"encoding/json"
	"fmt"
	"html"
	"html/template"
	"math"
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

// SVG renders the chart and its legend.
func (c Chart) SVG() template.HTML {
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
	var b strings.Builder
	if math.IsInf(xmin, 1) {
		fmt.Fprintf(&b, `<p class="empty">%s: no data</p>`, html.EscapeString(c.Title))
		return template.HTML(b.String())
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

	data := map[string]any{"xfmt": c.XFmt, "x0": xmin, "x1": xmax, "l": padL, "w": pw}
	var js []map[string]any
	for _, s := range c.Series {
		js = append(js, map[string]any{"n": s.Name, "s": s.Slot, "x": round3(s.X), "y": round3(s.Y)})
	}
	data["series"] = js
	raw, _ := json.Marshal(data)

	fmt.Fprintf(&b, `<figure class="chart" id="%s"><figcaption>%s</figcaption>`, c.ID, html.EscapeString(c.Title))
	fmt.Fprintf(&b, `<svg viewBox="0 0 %d %d" role="img" aria-label="%s" data-chart='%s'>`, c.W, c.H, html.EscapeString(c.Title), html.EscapeString(string(raw)))
	for _, bd := range c.Bands {
		x0, x1 := sx(math.Max(bd.From, xmin)), sx(math.Min(bd.Until, xmax))
		if x1 <= x0 {
			continue
		}
		cls := "band"
		if bd.Gap {
			cls = "gap"
		}
		fmt.Fprintf(&b, `<rect class="%s" x="%.1f" y="%d" width="%.1f" height="%.1f"><title>%s</title></rect>`, cls, x0, padT, x1-x0, ph, html.EscapeString(bd.Label))
		if !bd.Gap && bd.Label != "" {
			fmt.Fprintf(&b, `<text class="bandlabel" x="%.1f" y="%d">%s</text>`, x0+3, padT+10, html.EscapeString(bd.Label))
		}
	}
	for _, t := range niceTicks(ymin, ymax, 5) {
		y := sy(t)
		fmt.Fprintf(&b, `<line class="grid" x1="%d" x2="%.1f" y1="%.1f" y2="%.1f"/><text class="tick" x="%d" y="%.1f" text-anchor="end">%s</text>`,
			padL, padL+pw, y, y, padL-6, y+4, trimNum(t))
	}
	for _, t := range niceTicks(xmin, xmax, 8) {
		x := sx(t)
		fmt.Fprintf(&b, `<text class="tick" x="%.1f" y="%.1f" text-anchor="middle">%s</text>`, x, padT+ph+16, fmtX(c.XFmt, t))
	}
	fmt.Fprintf(&b, `<line class="axis" x1="%d" x2="%.1f" y1="%.1f" y2="%.1f"/>`, padL, padL+pw, padT+ph, padT+ph)
	fmt.Fprintf(&b, `<text class="axislabel" x="%.1f" y="%d" text-anchor="middle">%s</text>`, padL+pw/2, c.H-2, html.EscapeString(c.XLabel))
	fmt.Fprintf(&b, `<text class="axislabel" transform="translate(12 %.1f) rotate(-90)" text-anchor="middle">%s</text>`, padT+ph/2, html.EscapeString(c.YLabel))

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
			fmt.Fprintf(&b, `<path class="area s%d" d="%sZ"/>`, s.Slot, path.String())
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
			dash := ""
			if s.Dashed {
				dash = ` stroke-dasharray="5 4"`
			}
			fmt.Fprintf(&b, `<path class="line s%d" d="%s"%s/>`, s.Slot, path.String(), dash)
			if len(s.X) <= 12 {
				for j := range s.X {
					if !math.IsNaN(s.Y[j]) {
						fmt.Fprintf(&b, `<circle class="dot s%d" cx="%.1f" cy="%.1f" r="4"/>`, s.Slot, sx(s.X[j]), sy(s.Y[j]))
					}
				}
			}
		}
	}
	for _, h := range c.HLines {
		y := sy(h.Y)
		fmt.Fprintf(&b, `<line class="ref" x1="%d" x2="%.1f" y1="%.1f" y2="%.1f"/><text class="reflabel" x="%.1f" y="%.1f" text-anchor="end">%s</text>`,
			padL, padL+pw, y, y, padL+pw-4, y-4, html.EscapeString(h.Label))
	}
	for i, m := range c.Marks {
		if m.X < xmin || m.X > xmax {
			continue
		}
		// Labels step down in turn: events often come seconds apart.
		x := sx(m.X)
		fmt.Fprintf(&b, `<line class="mark" x1="%.1f" x2="%.1f" y1="%d" y2="%.1f"/><text class="marklabel" x="%.1f" y="%d">%s</text>`,
			x, x, padT, padT+ph, x+3, padT+24+14*(i%3), html.EscapeString(m.Label))
	}
	fmt.Fprintf(&b, `<line class="cross" x1="0" x2="0" y1="%d" y2="%.1f" visibility="hidden"/>`, padT, padT+ph)
	b.WriteString(`</svg><div class="legend">`)
	for _, s := range c.Series {
		fmt.Fprintf(&b, `<span><i class="sw s%d%s"></i>%s</span>`, s.Slot, map[bool]string{true: " dashed", false: ""}[s.Dashed], html.EscapeString(s.Name))
	}
	b.WriteString(`</div></figure>`)
	return template.HTML(b.String())
}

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
