package engine

import (
	"math"
	"math/rand"
	"testing"

	"tdoaweb/internal/geo"
	"tdoaweb/internal/solve"
)

var flatArea = solve.Box{E0: -40000, N0: -40000, E1: 40000, N1: 40000}

// events from a transmitter at tx, heard by receivers at pos, timing noise sigma ns
func flatEvents(r *rand.Rand, tx [2]float64, pos map[string][2]float64, sigma, sys float64) []solve.Event {
	var evs []solve.Event
	for i := 0; i < 60; i++ {
		var ev solve.Event
		for rx, p := range pos {
			d := math.Hypot(tx[0]-p[0], tx[1]-p[1])
			ev.Obs = append(ev.Obs, solve.Obs{Rx: rx, E: p[0], N: p[1], T: d/geo.C + r.NormFloat64()*sigma, SysNs: sys})
		}
		evs = append(evs, ev)
	}
	return evs
}

func share(g *solve.Grid) float64 {
	peak := 0.0
	for _, v := range g.P {
		peak = math.Max(peak, v)
	}
	n := 0
	for _, v := range g.P {
		if v >= peak/2 {
			n++
		}
	}
	return float64(n) / float64(len(g.P))
}

func TestFlatSurfaces(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	tx := [2]float64{15000, 20000}
	cases := []struct {
		name     string
		pos      map[string][2]float64
		sys      float64
		wantFlat bool
	}{
		{"two receivers 13 m apart", map[string][2]float64{"a": {0, 0}, "b": {9, 9}}, 3000, true},
		{"two receivers 13 m apart, calibrated", map[string][2]float64{"a": {0, 0}, "b": {9, 9}}, 0, true},
		{"two receivers 26 km apart (a band)", map[string][2]float64{"a": {-13000, 0}, "b": {13000, 0}}, 0, false},
		{"two receivers 26 km apart, uncalibrated", map[string][2]float64{"a": {-13000, 0}, "b": {13000, 0}}, 3000, false},
		{"four receivers", map[string][2]float64{"a": {-12000, -8000}, "b": {14000, -6000}, "c": {1000, 15000}, "d": {-9000, 9000}}, 0, false},
	}
	for _, c := range cases {
		g := solve.Defaults.Locate(flatEvents(r, tx, c.pos, 1500, c.sys), flatArea)
		t.Logf("%s: %.0f%% of the area within half the peak, radius %.0f m", c.name, 100*share(g), g.Radius)
		if flat(g) != c.wantFlat {
			t.Errorf("%s: flat=%v, want %v", c.name, flat(g), c.wantFlat)
		}
	}
}
