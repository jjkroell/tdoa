// Package solve turns arrival times at known receivers into where a
// transmission most likely came from.
//
// Model: receiver i at position p_i hears the transmission at t_i = T0 +
// |x - p_i|/c + e_i. T0 is unknown, so only differences between receivers
// carry information: for each pair the residual is
// (t_i - |x-p_i|/c) - (t_j - |x-p_j|/c). Errors are heavy-tailed (the earlier
// field work saw a second lump ~30 µs out), so each pair is scored with a
// Student-t loss rather than a square: one bad timestamp costs a bounded
// amount instead of dragging the answer away.
package solve

import (
	"math"
	"sort"

	"tdoaweb/internal/geo"
)

// Obs is one receiver's arrival time for one transmission.
type Obs struct {
	Rx      string
	E, N, U float64 // receiver position in the local frame, metres
	T       float64 // arrival time, ns, relative to any common reference
	// SysNs is the 1-sigma size of a fixed delay this receiver may still
	// have (0 once calibrated). It widens every pair it is in, and because
	// the same delay is in every event, more events do not shrink it.
	SysNs float64
}

// Event is one RF transmission heard by two or more receivers.
type Event struct {
	Obs []Obs
}

// Params tune the error model.
type Params struct {
	SigmaNs float64 // timing error of one receiver, ns (1-sigma core)
	Nu      float64 // Student-t degrees of freedom: lower = more outlier tolerant
}

// Defaults: 2 µs per receiver, ν = 4.
var Defaults = Params{SigmaNs: 2000, Nu: 4}

func (p Params) rho(z float64) float64 {
	return (p.Nu + 1) / 2 * math.Log1p(z*z/p.Nu)
}

// Cost is the robust misfit of one event at ground point (e, n). Zero is a
// perfect fit; each receiver pair adds a bounded penalty.
func (p Params) Cost(ev *Event, e, n float64) float64 {
	k := len(ev.Obs)
	if k < 2 {
		return 0
	}
	var v, sys [16]float64
	if k > len(v) {
		k = len(v)
	}
	for i := 0; i < k; i++ {
		o := &ev.Obs[i]
		d := math.Sqrt((e-o.E)*(e-o.E) + (n-o.N)*(n-o.N) + o.U*o.U)
		v[i] = o.T - d/geo.C
		sys[i] = o.SysNs * o.SysNs
	}
	s2 := 2 * p.SigmaNs * p.SigmaNs
	c := 0.0
	for i := 0; i < k; i++ {
		for j := i + 1; j < k; j++ {
			c += p.rho((v[i] - v[j]) / math.Sqrt(s2+sys[i]+sys[j]))
		}
	}
	// k(k-1)/2 pairs carry k-1 independent differences.
	return c * 2 / float64(k)
}

// Residuals returns each receiver's timing residual (ns) at (e, n), with the
// unknown send time removed by the median.
func Residuals(ev *Event, e, n float64) []float64 {
	r := make([]float64, len(ev.Obs))
	for i, o := range ev.Obs {
		d := math.Sqrt((e-o.E)*(e-o.E) + (n-o.N)*(n-o.N) + o.U*o.U)
		r[i] = o.T - d/geo.C
	}
	m := median(append([]float64(nil), r...))
	for i := range r {
		r[i] -= m
	}
	return r
}

// Box is a rectangle in the local frame.
type Box struct{ E0, N0, E1, N1 float64 }

// Grid is a probability surface over a Box.
type Grid struct {
	Box    Box
	NX, NY int
	P      []float64 // row-major from (E0, N1) top-left; sums to 1
	Best   [2]float64
	// Radius is the RMS distance of the probability mass from Best, metres.
	Radius float64
	// Mass is the share of probability inside 2*Radius of Best.
	Mass float64
}

// Heat scores every cell of box against all events and returns the relative
// likelihood surface. The total cost is tempered by the number of events:
// receivers share calibration errors, so events are not truly independent,
// and an untempered product would look far more certain than it is.
func (p Params) Heat(evs []Event, box Box, nx, ny int) *Grid {
	g := &Grid{Box: box, NX: nx, NY: ny, P: make([]float64, nx*ny)}
	dx, dy := (box.E1-box.E0)/float64(nx), (box.N1-box.N0)/float64(ny)
	cmin := math.Inf(1)
	for j := 0; j < ny; j++ {
		n := box.N1 - (float64(j)+0.5)*dy
		for i := 0; i < nx; i++ {
			e := box.E0 + (float64(i)+0.5)*dx
			c := 0.0
			for k := range evs {
				c += p.Cost(&evs[k], e, n)
			}
			g.P[j*nx+i] = c
			if c < cmin {
				cmin = c
				g.Best = [2]float64{e, n}
			}
		}
	}
	temp := math.Max(1, float64(len(evs))/25)
	// An uncalibrated receiver's delay is the same in every event, so it
	// is worth only a few events' confidence however many are heard.
	for _, ev := range evs {
		if hasSys(&ev) {
			temp = math.Max(temp, float64(len(evs))/UncalEvents)
			break
		}
	}
	sum := 0.0
	for i, c := range g.P {
		w := math.Exp(-(c - cmin) / temp)
		g.P[i] = w
		sum += w
	}
	m2 := 0.0
	for j := 0; j < ny; j++ {
		n := box.N1 - (float64(j)+0.5)*dy
		for i := 0; i < nx; i++ {
			e := box.E0 + (float64(i)+0.5)*dx
			g.P[j*nx+i] /= sum
			m2 += g.P[j*nx+i] * ((e-g.Best[0])*(e-g.Best[0]) + (n-g.Best[1])*(n-g.Best[1]))
		}
	}
	g.Radius = math.Sqrt(m2)
	r2 := 4 * math.Max(g.Radius*g.Radius, dx*dy)
	for j := 0; j < ny; j++ {
		n := box.N1 - (float64(j)+0.5)*dy
		for i := 0; i < nx; i++ {
			e := box.E0 + (float64(i)+0.5)*dx
			if (e-g.Best[0])*(e-g.Best[0])+(n-g.Best[1])*(n-g.Best[1]) <= r2 {
				g.Mass += g.P[j*nx+i]
			}
		}
	}
	return g
}

// Locate runs a coarse pass over box, then a fine pass over wherever the
// coarse pass left real probability, and returns the fine surface.
func (p Params) Locate(evs []Event, box Box) *Grid {
	coarse := p.Heat(evs, box, 120, 120)
	peak := 0.0
	for _, v := range coarse.P {
		peak = math.Max(peak, v)
	}
	dx, dy := (box.E1-box.E0)/120, (box.N1-box.N0)/120
	fb := Box{math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)}
	for j := 0; j < 120; j++ {
		for i := 0; i < 120; i++ {
			if coarse.P[j*120+i] < peak*0.01 {
				continue
			}
			e, n := box.E0+float64(i)*dx, box.N1-float64(j+1)*dy
			fb.E0, fb.N0 = math.Min(fb.E0, e), math.Min(fb.N0, n)
			fb.E1, fb.N1 = math.Max(fb.E1, e+dx), math.Max(fb.N1, n+dy)
		}
	}
	// Pad by two coarse cells, keep it square-ish and at least 600 m across.
	fb.E0, fb.N0, fb.E1, fb.N1 = fb.E0-2*dx, fb.N0-2*dy, fb.E1+2*dx, fb.N1+2*dy
	w, h := fb.E1-fb.E0, fb.N1-fb.N0
	side := math.Max(math.Max(w, h), 600)
	ce, cn := (fb.E0+fb.E1)/2, (fb.N0+fb.N1)/2
	fb = Box{ce - side/2, cn - side/2, ce + side/2, cn + side/2}
	return p.Heat(evs, fb, 140, 140)
}

// Fix finds the single best point for one event (needs 3+ receivers to be
// meaningful) by a grid seed and Nelder-Mead polish. rms is the residual
// spread in ns at that point.
func (p Params) Fix(ev *Event, box Box) (e, n, rms float64) {
	best := math.Inf(1)
	dx, dy := (box.E1-box.E0)/60, (box.N1-box.N0)/60
	for j := 0; j < 60; j++ {
		for i := 0; i < 60; i++ {
			x, y := box.E0+(float64(i)+0.5)*dx, box.N0+(float64(j)+0.5)*dy
			if c := p.Cost(ev, x, y); c < best {
				best, e, n = c, x, y
			}
		}
	}
	e, n = nelderMead(func(x, y float64) float64 { return p.Cost(ev, x, y) }, e, n, dx)
	r := Residuals(ev, e, n)
	s := 0.0
	for _, v := range r {
		s += v * v
	}
	return e, n, math.Sqrt(s / float64(len(r)))
}

func nelderMead(f func(x, y float64) float64, x0, y0, step float64) (float64, float64) {
	type pt struct{ x, y, v float64 }
	s := []pt{{x0, y0, 0}, {x0 + step, y0, 0}, {x0, y0 + step, 0}}
	for i := range s {
		s[i].v = f(s[i].x, s[i].y)
	}
	for it := 0; it < 200; it++ {
		sort.Slice(s, func(i, j int) bool { return s[i].v < s[j].v })
		if math.Abs(s[2].v-s[0].v) < 1e-9 && math.Hypot(s[2].x-s[0].x, s[2].y-s[0].y) < 0.5 {
			break
		}
		cx, cy := (s[0].x+s[1].x)/2, (s[0].y+s[1].y)/2
		r := pt{2*cx - s[2].x, 2*cy - s[2].y, 0}
		r.v = f(r.x, r.y)
		switch {
		case r.v < s[0].v:
			e := pt{3*cx - 2*s[2].x, 3*cy - 2*s[2].y, 0}
			if e.v = f(e.x, e.y); e.v < r.v {
				s[2] = e
			} else {
				s[2] = r
			}
		case r.v < s[1].v:
			s[2] = r
		default:
			c := pt{(cx + s[2].x) / 2, (cy + s[2].y) / 2, 0}
			if c.v = f(c.x, c.y); c.v < s[2].v {
				s[2] = c
			} else {
				for i := 1; i < 3; i++ {
					s[i] = pt{(s[0].x + s[i].x) / 2, (s[0].y + s[i].y) / 2, 0}
					s[i].v = f(s[i].x, s[i].y)
				}
			}
		}
	}
	sort.Slice(s, func(i, j int) bool { return s[i].v < s[j].v })
	return s[0].x, s[0].y
}

// RxCal is one receiver's estimated fixed delay.
type RxCal struct {
	Rx       string  `json:"rx"`
	OffsetNs float64 `json:"offsetNs"` // subtract from this receiver's times
	MADNs    float64 `json:"madNs"`    // spread of its residuals after correction
	N        int     `json:"n"`
}

// RefEvent is a transmission from a node whose position is known.
type RefEvent struct {
	Event
	E, N float64 // the transmitter, in the same frame
}

// Calibrate estimates each receiver's fixed delay from transmissions by
// nodes at known positions. Delays are relative, so they are centred to sum
// to zero; medians keep the second-lump outliers from biasing them.
func Calibrate(refs []RefEvent) []RxCal {
	type obsv struct {
		rx string
		v  float64
	}
	evs := make([][]obsv, 0, len(refs))
	rxs := map[string]bool{}
	for _, r := range refs {
		var row []obsv
		for _, o := range r.Obs {
			d := math.Sqrt((r.E-o.E)*(r.E-o.E) + (r.N-o.N)*(r.N-o.N) + o.U*o.U)
			row = append(row, obsv{o.Rx, o.T - d/geo.C})
			rxs[o.Rx] = true
		}
		if len(row) >= 2 {
			evs = append(evs, row)
		}
	}
	off := map[string]float64{}
	t0 := make([]float64, len(evs))
	for it := 0; it < 15; it++ {
		for k, row := range evs {
			xs := make([]float64, len(row))
			for i, o := range row {
				xs[i] = o.v - off[o.rx]
			}
			t0[k] = median(xs)
		}
		per := map[string][]float64{}
		for k, row := range evs {
			for _, o := range row {
				per[o.rx] = append(per[o.rx], o.v-t0[k])
			}
		}
		mean, cnt := 0.0, 0
		for rx, xs := range per {
			off[rx] = median(xs)
			mean += off[rx]
			cnt++
		}
		if cnt > 0 {
			mean /= float64(cnt)
			for rx := range off {
				off[rx] -= mean
			}
		}
	}
	res := map[string][]float64{}
	for k, row := range evs {
		for _, o := range row {
			res[o.rx] = append(res[o.rx], math.Abs(o.v-off[o.rx]-t0[k]))
		}
	}
	out := []RxCal{}
	for rx := range rxs {
		out = append(out, RxCal{Rx: rx, OffsetNs: off[rx], MADNs: median(res[rx]), N: len(res[rx])})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Rx < out[j].Rx })
	return out
}

func median(x []float64) float64 {
	if len(x) == 0 {
		return 0
	}
	sort.Float64s(x)
	if len(x)%2 == 1 {
		return x[len(x)/2]
	}
	return (x[len(x)/2-1] + x[len(x)/2]) / 2
}

// UncalEvents caps how many events' worth of confidence a surface gets
// while any of its receivers is uncalibrated.
const UncalEvents = 3

func hasSys(ev *Event) bool {
	for _, o := range ev.Obs {
		if o.SysNs > 0 {
			return true
		}
	}
	return false
}
