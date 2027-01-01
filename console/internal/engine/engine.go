// Package engine runs the solver over stored events: per-node location
// estimates with heat surfaces, per-event fixes, hyperbolas and calibration.
package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"log"
	"math"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"tdoaweb/internal/geo"
	"tdoaweb/internal/solve"
	"tdoaweb/internal/store"
)

// Engine is safe for concurrent use.
type Engine struct {
	st *store.Store

	mu     sync.Mutex
	frames map[bool]*frameInfo // by sim
	grids  map[string]*nodeGrid
	global map[heatKey]*cachedPNG
	auto   map[bool]*AutoStatus // last automatic calibration, by sim

	// Counters for metrics: passes run, node estimates made, and how long
	// the last pass took (nanoseconds).
	Passes, Estimates, LastPassNs atomic.Int64
}

type frameInfo struct {
	fr  *geo.Frame
	box solve.Box
	at  time.Time
	sig string
}

type nodeGrid struct {
	sites int // separate places behind the surface
	evs   int
	g     *solve.Grid
	fr    *geo.Frame
	png   []byte
	sim   bool
	built time.Time
}

type cachedPNG struct {
	png    []byte
	bounds [4]float64
	at     time.Time
}

func New(st *store.Store) *Engine {
	return &Engine{st: st, frames: map[bool]*frameInfo{}, grids: map[string]*nodeGrid{}, global: map[heatKey]*cachedPNG{}, auto: map[bool]*AutoStatus{}}
}

func (e *Engine) params() solve.Params {
	p := solve.Defaults
	p.SigmaNs = e.st.SettingFloat("solver.sigma_ns", p.SigmaNs)
	p.Nu = e.st.SettingFloat("solver.nu", p.Nu)
	if p.SigmaNs < 50 {
		p.SigmaNs = 50
	}
	if p.Nu < 1 {
		p.Nu = 1
	}
	return p
}

// uncalNs is how big a fixed delay an uncalibrated receiver is assumed to
// have (1 sigma).
func (e *Engine) uncalNs() float64 {
	return e.st.SettingFloat("cal.uncal_ns", 1500)
}

func (e *Engine) windowNs() int64 {
	d := e.st.SettingFloat("solver.window_days", 14)
	return time.Now().Add(-time.Duration(d * 24 * float64(time.Hour))).UnixNano()
}

// frame builds the local plane around the positioned receivers and a search
// box that reaches well past them.
func (e *Engine) frame(sim bool) (*frameInfo, error) {
	rxs, err := e.st.Receivers()
	if err != nil {
		return nil, err
	}
	var lats, lons []float64
	sig := ""
	for _, r := range rxs {
		if r.Sim == sim && r.Enabled && r.Lat != nil && r.Lon != nil {
			lats, lons = append(lats, *r.Lat), append(lons, *r.Lon)
			sig += fmt.Sprintf("%s@%.3f,%.3f;", r.ID, *r.Lat, *r.Lon) // ~100 m: GPS wander does not rebuild
		}
	}
	// Places a receiver has left still have packets in the window, and nodes near them.
	past, err := e.st.PastPlaces(context.Background(), e.windowNs(), sim)
	if err != nil {
		return nil, err
	}
	for _, p := range past {
		lats, lons = append(lats, p.Lat), append(lons, p.Lon)
		sig += fmt.Sprintf("past %s@%.3f,%.3f;", p.Receiver, p.Lat, p.Lon)
	}
	if len(lats) == 0 {
		return nil, errors.New("no receivers with a position yet")
	}
	e.mu.Lock()
	if f := e.frames[sim]; f != nil && f.sig == sig {
		e.mu.Unlock()
		return f, nil
	}
	e.mu.Unlock()
	clat, clon := mean(lats), mean(lons)
	fr := geo.NewFrame(clat, clon)
	box := solve.Box{E0: math.Inf(1), N0: math.Inf(1), E1: math.Inf(-1), N1: math.Inf(-1)}
	for i := range lats {
		x, y, _ := fr.ENU(lats[i], lons[i], 0)
		box.E0, box.N0, box.E1, box.N1 = math.Min(box.E0, x), math.Min(box.N0, y), math.Max(box.E1, x), math.Max(box.N1, y)
	}
	pad := e.st.SettingFloat("solver.pad_km", 40) * 1000
	ce, cn := (box.E0+box.E1)/2, (box.N0+box.N1)/2
	side := math.Max(box.E1-box.E0, box.N1-box.N0) + 2*pad
	f := &frameInfo{fr: fr, box: solve.Box{E0: ce - side/2, N0: cn - side/2, E1: ce + side/2, N1: cn + side/2}, at: time.Now(), sig: sig}
	e.mu.Lock()
	e.frames[sim] = f
	for k, g := range e.grids { // surfaces in the old frame no longer line up
		if g.sim == sim {
			delete(e.grids, k)
		}
	}
	dropGlobal(e.global, sim)
	e.mu.Unlock()
	return f, nil
}

func mean(x []float64) float64 {
	s := 0.0
	for _, v := range x {
		s += v
	}
	return s / float64(len(x))
}

// SiteM is how close two listening positions must be to count as one place.
// Receivers this near each other hear a packet within about one packet's
// timing noise (2 us), so together they say no more about where it came from
// than one of them does.
const SiteM = 500

// sites counts the separate places the observations were made from. Receivers
// side by side are one place; one receiver that has moved is several.
func sites(evs []solve.Event) int {
	var at [][2]float64
	for _, ev := range evs {
	next:
		for _, o := range ev.Obs {
			for _, p := range at {
				if math.Hypot(o.E-p[0], o.N-p[1]) < SiteM {
					continue next
				}
			}
			at = append(at, [2]float64{o.E, o.N})
		}
	}
	return len(at)
}

// toEvents groups observations by event, converts them to the frame and
// counts the separate places they were heard from. Times are made relative to each event's first arrival before going to
// float, so nanoseconds survive.
func toEvents(obs []store.SolverObs, fr *geo.Frame, uncalNs float64) ([]solve.Event, []int64, int) {
	var evs []solve.Event
	var ids []int64
	for i := 0; i < len(obs); {
		j := i
		for j < len(obs) && obs[j].EventID == obs[i].EventID {
			j++
		}
		if j-i >= 2 {
			base := obs[i].TNs
			var ev solve.Event
			for _, o := range obs[i:j] {
				x, y, u := fr.ENU(o.Lat, o.Lon, o.Alt)
				sys := 0.0
				if !o.Calibrated {
					sys = uncalNs
				}
				ev.Obs = append(ev.Obs, solve.Obs{Rx: o.Receiver, E: x, N: y, U: u, T: float64(o.TNs-base) - o.OffsetNs, SysNs: sys})
			}
			evs = append(evs, ev)
			ids = append(ids, obs[i].EventID)
		}
		i = j
	}
	return evs, ids, sites(evs)
}

// Run estimates nodes and fixes events until ctx ends.
func (e *Engine) Run(ctx context.Context) {
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	nextCal := time.Now().Add(time.Minute)
	for {
		if time.Now().After(nextCal) {
			nextCal = time.Now().Add(AutoEvery)
			for _, sim := range []bool{false, true} {
				if _, err := e.AutoCalibrate(ctx, sim, false); err != nil {
					log.Printf("calibrate: %v", err)
				}
			}
		}
		e.Pass(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Pass does one round of work.
func (e *Engine) Pass(ctx context.Context) {
	start := time.Now()
	defer func() { e.Passes.Add(1); e.LastPassNs.Store(int64(time.Since(start))) }()
	keys, err := e.st.NodesToEstimate(ctx)
	if err != nil {
		log.Printf("engine: %v", err)
		return
	}
	for _, k := range keys {
		if ctx.Err() != nil {
			return
		}
		err := e.EstimateNode(ctx, k)
		if err == nil {
			e.Estimates.Add(1)
		} else if !errors.Is(err, errNoData) {
			log.Printf("engine: %s: %v", k, err)
		}
	}
	e.fixEvents(ctx)
}

var errNoData = errors.New("no usable events")

// EstimateNode recomputes one node's surface and stores its estimate.
func (e *Engine) EstimateNode(ctx context.Context, key string) error {
	n, err := e.st.Node(ctx, key)
	if err != nil {
		return err
	}
	f, err := e.frame(n.Sim)
	if err != nil {
		e.st.ClearEstimate(key)
		return errNoData
	}
	obs, err := e.st.NodeObservations(ctx, key, e.windowNs(), 250, n.Sim)
	if err != nil {
		return err
	}
	evs, _, nsite := toEvents(obs, f.fr, e.uncalNs())
	if len(evs) == 0 {
		e.st.ClearEstimate(key)
		return errNoData
	}
	g := e.params().Locate(evs, f.box)
	if flat(g) {
		// The timing fits most of the search area about equally well (for
		// example two receivers metres apart): that says nothing about where
		// the node is, so it gets no estimate and paints no heat, rather
		// than a box over everything with a dot at an arbitrary spot.
		e.st.ClearEstimate(key)
		e.mu.Lock()
		if e.grids[key] != nil {
			delete(e.grids, key)
			dropGlobal(e.global, n.Sim)
		}
		e.mu.Unlock()
		return errNoData
	}
	lat, lon := f.fr.LatLon(g.Best[0], g.Best[1])
	if err := e.st.SetEstimate(key, lat, lon, g.Radius, g.Mass, len(evs), nsite); err != nil {
		return err
	}
	e.mu.Lock()
	e.grids[key] = &nodeGrid{sites: nsite, evs: len(evs), g: g, fr: f.fr, png: renderGrid(g, f.fr), sim: n.Sim, built: time.Now()}
	dropGlobal(e.global, n.Sim)
	e.mu.Unlock()
	return nil
}

// flat reports a surface with no location in it: at least FlatShare of the
// search area is within half of the peak likelihood. A real two-receiver
// band covers far less than that; a surface from receivers too close
// together to tell places apart covers nearly all of it.
func flat(g *solve.Grid) bool {
	peak := 0.0
	for _, v := range g.P {
		peak = math.Max(peak, v)
	}
	if peak <= 0 || len(g.P) == 0 {
		return true
	}
	n := 0
	for _, v := range g.P {
		if v >= peak/2 {
			n++
		}
	}
	return float64(n) >= FlatShare*float64(len(g.P))
}

// FlatShare is the share of the search area past which a surface counts as flat.
const FlatShare = 0.5

func (e *Engine) fixEvents(ctx context.Context) {
	ids, err := e.st.EventsWithoutFix(ctx, time.Now().Add(-48*time.Hour).UnixNano())
	if err != nil {
		return
	}
	for _, id := range ids {
		sim, err := e.st.EventSim(id)
		if err != nil {
			continue
		}
		f, err := e.frame(sim)
		if err != nil {
			return
		}
		obs, err := e.st.EventObservations(ctx, "", id, 0, 1, sim)
		if err != nil {
			continue
		}
		evs, _, nsite := toEvents(obs, f.fr, e.uncalNs())
		if len(evs) != 1 || nsite < 3 {
			e.st.MarkNoFix(id)
			continue
		}
		x, y, rms := e.params().Fix(&evs[0], f.box)
		lat, lon := f.fr.LatLon(x, y)
		e.st.SetEventFix(id, lat, lon, rms)
	}
}

// InvalidateAll drops cached surfaces and frames (after calibration or a
// receiver change) and marks every node for re-estimation.
func (e *Engine) InvalidateAll() {
	e.mu.Lock()
	e.frames = map[bool]*frameInfo{}
	e.grids = map[string]*nodeGrid{}
	e.global = map[heatKey]*cachedPNG{}
	e.mu.Unlock()
	e.st.InvalidateEstimates()
	e.st.DB.Exec(`UPDATE events SET fix_lat=NULL, fix_lon=NULL, fix_rms_ns=NULL WHERE n_rx>=3`)
}

// ---------- heat images ----------

// palette: transparent -> deep violet -> magenta -> amber -> near white.
func heatColor(v float64) color.NRGBA {
	if v <= 0.004 {
		return color.NRGBA{}
	}
	stops := []struct {
		at      float64
		r, g, b float64
	}{{0, 40, 10, 90}, {0.35, 150, 20, 140}, {0.65, 240, 90, 50}, {0.88, 255, 200, 60}, {1, 255, 250, 220}}
	v = math.Min(1, v)
	k := 0
	for k < len(stops)-2 && v > stops[k+1].at {
		k++
	}
	a, b := stops[k], stops[k+1]
	t := (v - a.at) / (b.at - a.at)
	alpha := math.Min(1, math.Pow(v, 0.55)*1.15) * 215
	return color.NRGBA{uint8(a.r + (b.r-a.r)*t), uint8(a.g + (b.g-a.g)*t), uint8(a.b + (b.b-a.b)*t), uint8(alpha)}
}

// The map draws a picture stretched evenly in longitude and in Web Mercator
// y. The solver's grids are flat east/north metres, which do not line up
// with that over tens of kilometres (a 180 km box is out by over a km at
// its edges). So every picture is painted pixel by pixel in the map's own
// coordinates, each pixel looked up in the grid where it really falls.

func mercY(lat float64) float64 {
	return math.Log(math.Tan(math.Pi/4 + lat*math.Pi/360))
}

func mercLat(y float64) float64 {
	return (2*math.Atan(math.Exp(y)) - math.Pi/2) * 180 / math.Pi
}

// boxBounds covers a flat box in [south, west, north, east], taking every
// corner and edge midpoint so the curved outline stays inside.
func boxBounds(b solve.Box, fr *geo.Frame) [4]float64 {
	out := [4]float64{90, 180, -90, -180}
	for _, e := range []float64{b.E0, (b.E0 + b.E1) / 2, b.E1} {
		for _, n := range []float64{b.N0, (b.N0 + b.N1) / 2, b.N1} {
			lat, lon := fr.LatLon(e, n)
			out[0], out[1] = math.Min(out[0], lat), math.Min(out[1], lon)
			out[2], out[3] = math.Max(out[2], lat), math.Max(out[3], lon)
		}
	}
	return out
}

// paint fills a W×H picture over bd; value returns 0..1 for a flat point.
func paint(fr *geo.Frame, bd [4]float64, W, H int, value func(e, n float64) float64) []byte {
	img := image.NewNRGBA(image.Rect(0, 0, W, H))
	yN, yS := mercY(bd[2]), mercY(bd[0])
	for j := 0; j < H; j++ {
		lat := mercLat(yN - (float64(j)+0.5)/float64(H)*(yN-yS))
		for i := 0; i < W; i++ {
			lon := bd[1] + (float64(i)+0.5)/float64(W)*(bd[3]-bd[1])
			e, n, _ := fr.ENU(lat, lon, 0)
			if v := value(e, n); v > 0 {
				img.SetNRGBA(i, j, heatColor(v))
			}
		}
	}
	var buf bytes.Buffer
	png.Encode(&buf, img)
	return buf.Bytes()
}

// sampleGrid is a grid's value at a flat point scaled to its peak, 0 outside.
func sampleGrid(g *solve.Grid, peak, e, n float64) float64 {
	if peak <= 0 || e < g.Box.E0 || e > g.Box.E1 || n < g.Box.N0 || n > g.Box.N1 {
		return 0
	}
	gx, gy := (g.Box.E1-g.Box.E0)/float64(g.NX), (g.Box.N1-g.Box.N0)/float64(g.NY)
	return bilinear(g, (e-g.Box.E0)/gx-0.5, (g.Box.N1-n)/gy-0.5) / peak
}

func gridPeak(g *solve.Grid) float64 {
	peak := 0.0
	for _, p := range g.P {
		peak = math.Max(peak, p)
	}
	return peak
}

func renderGrid(g *solve.Grid, fr *geo.Frame) []byte {
	peak := gridPeak(g)
	return paint(fr, boxBounds(g.Box, fr), 2*g.NX, 2*g.NY, func(e, n float64) float64 { return sampleGrid(g, peak, e, n) })
}

// Bounds of a grid's picture as [south, west, north, east].
func gridBounds(g *solve.Grid, fr *geo.Frame) [4]float64 {
	return boxBounds(g.Box, fr)
}

// NodeHeat returns a node's surface as a PNG and its bounds. It computes the
// surface if it is not cached.
func (e *Engine) NodeHeat(ctx context.Context, key string) ([]byte, [4]float64, error) {
	e.mu.Lock()
	ng := e.grids[key]
	e.mu.Unlock()
	if ng == nil {
		if err := e.EstimateNode(ctx, key); err != nil {
			return nil, [4]float64{}, err
		}
		e.mu.Lock()
		ng = e.grids[key]
		e.mu.Unlock()
		if ng == nil {
			return nil, [4]float64{}, errNoData
		}
	}
	return ng.png, gridBounds(ng.g, ng.fr), nil
}

// GlobalHeat paints every estimated node's surface into one picture over the
// whole search area. Each node is scaled to its own peak, so a weak node
// shows as clearly as a busy one; overlapping nodes take the brighter.
func (e *Engine) GlobalHeat(ctx context.Context, sim, rough bool) ([]byte, [4]float64, error) {
	hk := heatKey{sim, rough}
	e.mu.Lock()
	if c := e.global[hk]; c != nil && time.Since(c.at) < 30*time.Second {
		e.mu.Unlock()
		return c.png, c.bounds, nil
	}
	e.mu.Unlock()
	f, err := e.frame(sim)
	if err != nil {
		return nil, [4]float64{}, err
	}
	// Make sure every node with an estimate has a surface in memory.
	nodes, err := e.st.Nodes(ctx, sim)
	if err != nil {
		return nil, [4]float64{}, err
	}
	built := 0
	for _, n := range nodes {
		if n.EstLat == nil {
			continue
		}
		e.mu.Lock()
		have := e.grids[n.Key] != nil
		e.mu.Unlock()
		if !have && built < 40 {
			e.EstimateNode(ctx, n.Key)
			built++
		}
	}
	const W = 1024 // ~180 m pixels over the sim area; spots are often ~200 m
	type layer struct {
		g    *solve.Grid
		peak float64
	}
	var layers []layer
	e.mu.Lock()
	for _, ng := range e.grids {
		// Rough nodes (bands from two places, one-off transmissions, spots
		// wider than RoughM) stay out of the overview unless asked for:
		// they are long smears that hide the real spots, and the map hides
		// their dots on the same terms. They always show when that node is
		// opened on its own.
		if ng.sim != sim || ng.fr != f.fr {
			continue
		}
		if !rough && (ng.sites < 3 || ng.evs < 3 || ng.g.Radius >= RoughM) {
			continue
		}
		if p := gridPeak(ng.g); p > 0 {
			layers = append(layers, layer{ng.g, p})
		}
	}
	e.mu.Unlock()
	bd := boxBounds(f.box, f.fr)
	pic := paint(f.fr, bd, W, W, func(x, y float64) float64 {
		v := 0.0
		for _, l := range layers {
			v = math.Max(v, sampleGrid(l.g, l.peak, x, y))
		}
		return v
	})
	c := &cachedPNG{png: pic, bounds: bd, at: time.Now()}
	e.mu.Lock()
	e.global[hk] = c
	e.mu.Unlock()
	return c.png, c.bounds, nil
}

func bilinear(g *solve.Grid, fi, fj float64) float64 {
	i0, j0 := int(math.Floor(fi)), int(math.Floor(fj))
	ti, tj := fi-float64(i0), fj-float64(j0)
	at := func(i, j int) float64 {
		i, j = max(0, min(g.NX-1, i)), max(0, min(g.NY-1, j))
		return g.P[j*g.NX+i]
	}
	return (at(i0, j0)*(1-ti)+at(i0+1, j0)*ti)*(1-tj) + (at(i0, j0+1)*(1-ti)+at(i0+1, j0+1)*ti)*tj
}

// ---------- one event: hyperbolas ----------

type Curve struct {
	A      string       `json:"a"`
	B      string       `json:"b"`
	Pts    [][2]float64 `json:"pts"`
	DtNs   float64      `json:"dtNs"`
	Branch string       `json:"branch"`
}

type Geometry struct {
	EventID   int64          `json:"eventId"`
	Receivers []GeoRx        `json:"receivers"`
	Curves    []Curve        `json:"curves"`
	Fix       *[2]float64    `json:"fix,omitempty"`
	FixRmsNs  float64        `json:"fixRmsNs,omitempty"`
	Residual  map[string]int `json:"residualNs,omitempty"`
	Note      string         `json:"note,omitempty"`
}

type GeoRx struct {
	ID     string  `json:"id"`
	Lat    float64 `json:"lat"`
	Lon    float64 `json:"lon"`
	RelNs  float64 `json:"relNs"`
	Offset float64 `json:"offsetNs"`
}

// EventGeometry draws, for each receiver pair, the curve of points whose
// distance difference matches the measured time difference.
func (e *Engine) EventGeometry(ctx context.Context, id int64) (*Geometry, error) {
	sim, err := e.st.EventSim(id)
	if err != nil {
		return nil, err
	}
	f, err := e.frame(sim)
	if err != nil {
		return nil, err
	}
	obs, err := e.st.EventObservations(ctx, "", id, 0, 1, sim)
	if err != nil {
		return nil, err
	}
	geo := &Geometry{EventID: id}
	evs, _, nsite := toEvents(obs, f.fr, e.uncalNs())
	if len(evs) != 1 {
		geo.Note = "fewer than two positioned receivers heard this"
		for _, o := range obs {
			geo.Receivers = append(geo.Receivers, GeoRx{ID: o.Receiver, Lat: o.Lat, Lon: o.Lon})
		}
		return geo, nil
	}
	ev := evs[0]
	for i, o := range ev.Obs {
		geo.Receivers = append(geo.Receivers, GeoRx{ID: o.Rx, Lat: obs[i].Lat, Lon: obs[i].Lon, RelNs: o.T, Offset: obs[i].OffsetNs})
	}
	sort.Slice(geo.Receivers, func(i, j int) bool { return geo.Receivers[i].RelNs < geo.Receivers[j].RelNs })
	reach := math.Max(f.box.E1-f.box.E0, f.box.N1-f.box.N0)
	for i := 0; i < len(ev.Obs); i++ {
		for j := i + 1; j < len(ev.Obs); j++ {
			c := hyperbola(ev.Obs[i], ev.Obs[j], reach, f.fr)
			if c != nil {
				geo.Curves = append(geo.Curves, *c)
			}
		}
	}
	if nsite >= 3 {
		x, y, rms := e.params().Fix(&ev, f.box)
		la, lo := f.fr.LatLon(x, y)
		geo.Fix, geo.FixRmsNs = &[2]float64{la, lo}, rms
		geo.Residual = map[string]int{}
		for k, r := range solve.Residuals(&ev, x, y) {
			geo.Residual[ev.Obs[k].Rx] = int(r)
		}
	} else {
		geo.Note = "heard from two places: that gives a curve, not a point, and the transmitter is somewhere along it"
		if nsite < 2 {
			geo.Note = "every receiver that heard this was in the same place, so it says nothing about where the transmitter is"
		}
	}
	return geo, nil
}

func hyperbola(a, b solve.Obs, reach float64, fr *geo.Frame) *Curve {
	// Points P with |P-a| - |P-b| = c*(ta - tb).
	dd := (a.T - b.T) * geo.C
	fx, fy := b.E-a.E, b.N-a.N
	foc := math.Hypot(fx, fy) / 2
	half := dd / 2
	cv := &Curve{A: a.Rx, B: b.Rx, DtNs: a.T - b.T}
	if foc < 1 || math.Abs(half) >= foc {
		cv.Branch = "impossible"
		return cv // time difference larger than the baseline allows: a bad stamp
	}
	ux, uy := fx/(2*foc), fy/(2*foc) // unit a->b
	mx, my := (a.E+b.E)/2, (a.N+b.N)/2
	bb := math.Sqrt(foc*foc - half*half)
	// d_a - d_b > 0 means nearer b: the branch on b's side (+x).
	sgn := 1.0
	if half < 0 {
		sgn = -1
	}
	aa := math.Abs(half)
	umax := math.Asinh(reach / math.Max(bb, 1))
	for k := -60; k <= 60; k++ {
		u := umax * float64(k) / 60
		x, y := sgn*aa*math.Cosh(u), bb*math.Sinh(u)
		E, N := mx+x*ux-y*uy, my+x*uy+y*ux
		la, lo := fr.LatLon(E, N)
		cv.Pts = append(cv.Pts, [2]float64{math.Round(la*1e6) / 1e6, math.Round(lo*1e6) / 1e6})
	}
	cv.Branch = "ok"
	return cv
}

// ---------- calibration ----------

type CalResult struct {
	Receivers []CalRow `json:"receivers"`
	Events    int      `json:"events"`
	Refs      int      `json:"refs"`
	Note      string   `json:"note,omitempty"`
}

type CalRow struct {
	solve.RxCal
	Current float64 `json:"currentNs"`
}

// Calibrate estimates receiver delays from reference transmitters. It does
// not apply them.
func (e *Engine) Calibrate(ctx context.Context, sim bool) (*CalResult, error) {
	f, err := e.frame(sim)
	if err != nil {
		return nil, err
	}
	obs, refs, err := e.st.ReferenceObservations(ctx, e.windowNs(), sim)
	if err != nil {
		return nil, err
	}
	res := &CalResult{Refs: len(refs)}
	if len(refs) == 0 {
		res.Note = "mark at least one node with a known position as a reference"
		return res, nil
	}
	var rev []solve.RefEvent
	for i := 0; i < len(obs); {
		j := i
		for j < len(obs) && obs[j].EventID == obs[i].EventID {
			j++
		}
		if j-i >= 2 {
			p := refs[obs[i].Node]
			x, y, _ := f.fr.ENU(p[0], p[1], 0)
			base := obs[i].TNs
			var ev solve.Event
			for _, o := range obs[i:j] {
				ox, oy, ou := f.fr.ENU(o.Lat, o.Lon, o.Alt)
				ev.Obs = append(ev.Obs, solve.Obs{Rx: o.Receiver, E: ox, N: oy, U: ou, T: float64(o.TNs - base)})
			}
			rev = append(rev, solve.RefEvent{Event: ev, E: x, N: y})
		}
		i = j
	}
	res.Events = len(rev)
	if len(rev) == 0 {
		res.Note = "no reference transmission has been heard by two receivers yet"
		return res, nil
	}
	rxs, _ := e.st.Receivers()
	cur := map[string]float64{}
	for _, r := range rxs {
		cur[r.ID] = r.OffsetNs
	}
	for _, c := range solve.Calibrate(rev) {
		res.Receivers = append(res.Receivers, CalRow{RxCal: c, Current: cur[c.Rx]})
	}
	return res, nil
}

// ---------- automatic calibration ----------

// AutoEvery is how often calibration runs by itself.
const AutoEvery = 10 * time.Minute

// AutoStatus is what the last automatic calibration did.
type AutoStatus struct {
	At      int64       `json:"at"`
	Note    string      `json:"note,omitempty"`
	Changes []AutoShift `json:"changes"`
	Held    []AutoHeld  `json:"held"`
}

type AutoShift struct {
	Rx   string  `json:"rx"`
	From float64 `json:"fromNs"`
	To   float64 `json:"toNs"`
}

// AutoHeld is a receiver left alone, and why.
type AutoHeld struct {
	Rx  string `json:"rx"`
	Why string `json:"why"`
}

// AutoOn says whether calibration runs by itself (default on).
func (e *Engine) AutoOn() bool { return e.st.Setting("cal.auto", "1") == "1" }

// LastAuto returns the last automatic run for one side.
func (e *Engine) LastAuto(sim bool) *AutoStatus {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.auto[sim]
}

// AutoCalibrate works out offsets from the admin-marked references and
// applies the ones the evidence supports. Only references an admin chose
// are used: a node's advertised position is its own claim, and one wrong
// or false claim would skew every receiver. A receiver changes only with
// enough reference arrivals and a tight spread; once calibrated it moves
// halfway to each new answer, so one odd batch cannot throw the map off.
// force runs it even when automatic calibration is paused.
func (e *Engine) AutoCalibrate(ctx context.Context, sim bool, force bool) (*AutoStatus, error) {
	if !force && !e.AutoOn() {
		return nil, nil
	}
	st := &AutoStatus{At: time.Now().Unix(), Changes: []AutoShift{}, Held: []AutoHeld{}}
	defer func() {
		e.mu.Lock()
		e.auto[sim] = st
		e.mu.Unlock()
	}()
	res, err := e.Calibrate(ctx, sim)
	if err != nil {
		st.Note = err.Error()
		return st, nil // no receivers yet is not a failure
	}
	if res.Note != "" {
		st.Note = res.Note
		return st, nil
	}
	rxs, err := e.st.Receivers()
	if err != nil {
		return st, err
	}
	byID := map[string]store.Receiver{}
	for _, r := range rxs {
		byID[r.ID] = r
	}
	minN := int(e.st.SettingFloat("cal.min_samples", 50))
	maxMAD := e.st.SettingFloat("cal.max_spread_ns", 3000)
	for _, c := range res.Receivers {
		r, ok := byID[c.Rx]
		if !ok || r.Sim != sim {
			continue
		}
		switch {
		case c.N < minN:
			st.Held = append(st.Held, AutoHeld{c.Rx, fmt.Sprintf("%d reference arrivals, needs %d", c.N, minN)})
			continue
		case c.MADNs > maxMAD:
			st.Held = append(st.Held, AutoHeld{c.Rx, fmt.Sprintf("spread %.0f ns, over the %.0f ns limit", c.MADNs, maxMAD)})
			continue
		}
		to := c.OffsetNs
		if r.CalAt > 0 {
			to = r.OffsetNs + (c.OffsetNs-r.OffsetNs)/2
		}
		to = math.Round(to)
		if r.CalAt > 0 && math.Abs(to-r.OffsetNs) < 50 { // 50 ns ≈ 15 m: not worth a recompute
			continue
		}
		if err := e.st.SetCalibration(c.Rx, to, "auto", c.N, c.MADNs); err != nil {
			return st, err
		}
		st.Changes = append(st.Changes, AutoShift{c.Rx, r.OffsetNs, to})
	}
	if len(st.Changes) > 0 {
		b, _ := json.Marshal(st.Changes)
		e.st.Audit("(auto)", "", "calibration.auto", string(b))
		e.InvalidateSim(sim)
	}
	return st, nil
}

// InvalidateSim drops one side's surfaces and marks its estimates stale.
func (e *Engine) InvalidateSim(sim bool) {
	e.mu.Lock()
	for k, g := range e.grids {
		if g.sim == sim {
			delete(e.grids, k)
		}
	}
	dropGlobal(e.global, sim)
	e.mu.Unlock()
	e.st.InvalidateSim(sim)
}

// RoughM is the spot radius past which an estimate counts as rough; the
// console uses the same line for its Rough layer.
const RoughM = 4000

type heatKey struct{ sim, rough bool }

func dropGlobal(m map[heatKey]*cachedPNG, sim bool) {
	delete(m, heatKey{sim, false})
	delete(m, heatKey{sim, true})
}
