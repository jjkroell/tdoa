package solve

import (
	"math"
	"math/rand"
	"testing"

	"tdoaweb/internal/geo"
)

var rxPos = map[string][2]float64{"a": {-12000, -8000}, "b": {14000, -6000}, "c": {1000, 15000}, "d": {-9000, 9000}}

func synth(r *rand.Rand, tx [2]float64, sigma float64, offs map[string]float64, outlier float64) Event {
	var ev Event
	t0 := r.Float64() * 1e6
	for rx, p := range rxPos {
		d := math.Hypot(tx[0]-p[0], tx[1]-p[1])
		t := t0 + d/geo.C + r.NormFloat64()*sigma + offs[rx]
		if r.Float64() < outlier {
			t += 30000 // the "second lump"
		}
		ev.Obs = append(ev.Obs, Obs{Rx: rx, E: p[0], N: p[1], T: t})
	}
	return ev
}

var area = Box{-30000, -30000, 30000, 30000}

func TestFixFindsTransmitter(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	tx := [2]float64{3000, 2000}
	ev := synth(r, tx, 200, nil, 0)
	e, n, rms := Defaults.Fix(&ev, area)
	if d := math.Hypot(e-tx[0], n-tx[1]); d > 300 {
		t.Fatalf("fix %0.f m off (rms %.0f ns)", d, rms)
	}
}

func TestHeatConvergesDespiteOutliers(t *testing.T) {
	r := rand.New(rand.NewSource(2))
	tx := [2]float64{-4000, 6000}
	var evs []Event
	for i := 0; i < 200; i++ {
		evs = append(evs, synth(r, tx, 2000, nil, 0.1)) // 2 µs noise, 10% of times 30 µs late
	}
	g := Defaults.Locate(evs, area)
	d := math.Hypot(g.Best[0]-tx[0], g.Best[1]-tx[1])
	if d > 500 {
		t.Fatalf("best point %.0f m off", d)
	}
	if g.Radius <= 0 || g.Radius > 2000 {
		t.Fatalf("radius %.0f m", g.Radius)
	}
	sum := 0.0
	for _, p := range g.P {
		sum += p
	}
	if math.Abs(sum-1) > 1e-6 {
		t.Fatalf("probabilities sum to %f", sum)
	}
}

func TestTwoReceiversGiveABandNotAPoint(t *testing.T) {
	r := rand.New(rand.NewSource(3))
	var evs []Event
	for i := 0; i < 50; i++ {
		ev := synth(r, [2]float64{0, 0}, 1000, nil, 0)
		ev.Obs = ev.Obs[:0]
		for _, rx := range []string{"a", "b"} {
			p := rxPos[rx]
			ev.Obs = append(ev.Obs, Obs{Rx: rx, E: p[0], N: p[1], T: math.Hypot(p[0], p[1])/geo.C + r.NormFloat64()*1000})
		}
		evs = append(evs, ev)
	}
	g := Defaults.Locate(evs, area)
	if g.Radius < 3000 {
		t.Fatalf("two receivers claimed a %0.f m radius; a hyperbola cannot do that", g.Radius)
	}
}

func TestCalibrateRecoversOffsets(t *testing.T) {
	r := rand.New(rand.NewSource(4))
	offs := map[string]float64{"a": 2500, "b": -1500, "c": 0, "d": -1000}
	var refs []RefEvent
	for i := 0; i < 300; i++ {
		tx := [2]float64{float64(i%7)*3000 - 9000, float64(i%5)*3000 - 6000}
		refs = append(refs, RefEvent{synth(r, tx, 500, offs, 0.05), tx[0], tx[1]})
	}
	for _, c := range Calibrate(refs) {
		if math.Abs(c.OffsetNs-offs[c.Rx]) > 150 {
			t.Errorf("%s offset %.0f, want %.0f", c.Rx, c.OffsetNs, offs[c.Rx])
		}
	}
}

func TestFrameRoundTrip(t *testing.T) {
	fr := geo.NewFrame(49.25, -123.0)
	e, n, _ := fr.ENU(49.3, -122.9, 0)
	lat, lon := fr.LatLon(e, n)
	if math.Abs(lat-49.3) > 1e-6 || math.Abs(lon+122.9) > 1e-6 {
		t.Fatalf("round trip %f %f", lat, lon)
	}
	// Distance uses a sphere; the frame uses the WGS84 ellipsoid: ~0.3% apart at 49°N.
	if d := geo.Distance(49.25, -123, 49.3, -122.9); math.Abs(d-math.Hypot(e, n)) > d*0.005 {
		t.Fatalf("distance %f vs plane %f", d, math.Hypot(e, n))
	}
}

// Uncalibrated receivers carry a hidden fixed delay that more events cannot
// average away. Flagged with SysNs, the surface must stay wide enough to
// hold the true position; unflagged, it claims far more than it knows.
func TestUncalibratedReceiversWidenTheSurface(t *testing.T) {
	offs := map[string]float64{"a": 1800, "b": -1500, "c": 900, "d": -1200}
	r := rand.New(rand.NewSource(7))
	tx := [2]float64{2000, -3000}
	var plain, flagged []Event
	for i := 0; i < 200; i++ {
		ev := synth(r, tx, 1500, offs, 0.05)
		plain = append(plain, ev)
		f := Event{Obs: append([]Obs(nil), ev.Obs...)}
		for k := range f.Obs {
			f.Obs[k].SysNs = 1500
		}
		flagged = append(flagged, f)
	}
	gp, gf := Defaults.Locate(plain, area), Defaults.Locate(flagged, area)
	dp := math.Hypot(gp.Best[0]-tx[0], gp.Best[1]-tx[1])
	df := math.Hypot(gf.Best[0]-tx[0], gf.Best[1]-tx[1])
	t.Logf("plain: %.0f m off, radius %.0f m; flagged: %.0f m off, radius %.0f m", dp, gp.Radius, df, gf.Radius)
	if gf.Radius < 2*gp.Radius {
		t.Fatalf("flagged radius %.0f m is not much wider than plain %.0f m", gf.Radius, gp.Radius)
	}
	if df > 2.5*gf.Radius {
		t.Fatalf("truth %.0f m off, outside 2.5× the flagged radius %.0f m", df, gf.Radius)
	}
}
