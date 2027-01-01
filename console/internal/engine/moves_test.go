package engine

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"testing"
	"time"

	"tdoaweb/internal/geo"
	"tdoaweb/internal/store"
)

// Invented positions: two fixed receivers side by side, a third that starts
// beside them and is then taken 20 km east, a reference and a node to find.
var (
	home  = [2]float64{49.30, -124.30}
	away  = [2]float64{49.22, -124.05}
	refP  = [2]float64{49.38, -124.80}
	nodeP = [2]float64{49.15, -124.30}
)

func status(t *testing.T, st *store.Store, id string, p [2]float64, up int64) {
	t.Helper()
	if err := st.UpdateReceiverStatus(id, "mqtt", false, store.ReceiverStatus{Locked: true, HasPos: true, Lat: p[0], Lon: p[1],
		JSON: fmt.Sprintf(`{"up":%d}`, up)}); err != nil {
		t.Fatal(err)
	}
}

func hear(t *testing.T, st *store.Store, key string, tx [2]float64, sec int64, rx map[string][2]float64) {
	t.Helper()
	ev := store.NewEvent{TNs: sec * 1e9, Node: key, Prefix: "AAAA", IDBytes: 32, Len: 20, Raw: []byte{1}}
	for id, p := range rx {
		ev.Arrivals = append(ev.Arrivals, store.Arrival{Receiver: id, TNs: sec*1e9 + int64(geo.Distance(tx[0], tx[1], p[0], p[1])/geo.C)})
	}
	if _, err := st.SaveEvent(ev); err != nil {
		t.Fatal(err)
	}
}

func setup(t *testing.T) (*store.Store, *Engine, int64) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	on := true
	for _, id := range []string{"a", "b", "m"} {
		status(t, st, id, home, 0)
		st.EditReceiver(id, store.ReceiverEdit{Enabled: &on})
	}
	now := time.Now().Unix()
	all := map[string][2]float64{"a": home, "b": home, "m": home}
	// Days at home hearing the reference, then a trip that never does.
	for i := int64(0); i < 200; i++ {
		hear(t, st, "pk:REF", refP, now-90000-i*60, all)
	}
	all["m"] = away
	for i := int64(0); i < 100; i++ {
		hear(t, st, "pk:NODE", nodeP, now-9000+i*30, all)
	}
	st.SetReference("pk:REF", true, &refP[0], &refP[1], "")
	return st, New(st), now
}

func offsets(t *testing.T, st *store.Store, e *Engine) {
	t.Helper()
	if _, err := e.AutoCalibrate(context.Background(), false, true); err != nil {
		t.Fatal(err)
	}
	rxs, _ := st.Receivers()
	for _, r := range rxs {
		if math.Abs(r.OffsetNs) > 50 {
			t.Errorf("%s offset %.0f ns, want about 0", r.ID, r.OffsetNs)
		}
	}
}

func TestMovedReceiverKeepsItsOldPlaces(t *testing.T) {
	st, e, now := setup(t)
	ctx := context.Background()
	// Recorded by hand: away from before the trip's packets until an hour
	// after them, then home again.
	for _, p := range []struct {
		since int64
		pos   [2]float64
	}{{now - 10000, away}, {now - 5000, home}} {
		if err := st.SetPlace("m", p.since, p.pos[0], p.pos[1], 0); err != nil {
			t.Fatal(err)
		}
	}
	offsets(t, st, e)

	// A busy evening back home must not push the trip out.
	for i := int64(0); i < 400; i++ {
		hear(t, st, "pk:NODE", nodeP, now-4900+i*10, map[string][2]float64{"a": home, "b": home, "m": home})
	}
	if err := e.EstimateNode(ctx, "pk:NODE"); err != nil {
		t.Fatal(err)
	}
	obs, _ := st.NodeObservations(ctx, "pk:NODE", 0, 250, false)
	trip, ids := 0, map[int64]bool{}
	for _, o := range obs {
		ids[o.EventID] = true
		if o.Receiver == "m" && math.Abs(o.Lat-away[0]) < 1e-9 {
			trip++
		}
	}
	if trip < 80 || len(ids) > 250 {
		t.Errorf("trip packets used %d of %d events", trip, len(ids))
	}
	// Two sites give a curve: the estimate must sit on it, i.e. have the
	// same distance difference as the true position.
	n, _ := st.Node(ctx, "pk:NODE")
	if n.EstLat == nil {
		t.Fatal("no estimate")
	}
	dd := func(la, lo float64) float64 {
		return geo.Distance(la, lo, away[0], away[1]) - geo.Distance(la, lo, home[0], home[1])
	}
	if d := math.Abs(dd(*n.EstLat, *n.EstLon) - dd(nodeP[0], nodeP[1])); d > 1500 {
		t.Errorf("estimate is %.0f m off the measured curve", d)
	}
}

func TestMoveIsNoticedFromGPS(t *testing.T) {
	st, e, now := setup(t)
	ctx := context.Background()
	status(t, st, "m", [2]float64{home[0] + 0.001, home[1]}, 0) // 110 m: wander
	if ps, _ := st.Places(ctx, "m"); len(ps) != 1 {
		t.Fatalf("GPS wander made a place: %+v", ps)
	}
	status(t, st, "m", home, 0)
	// Last heard from at home three hours ago, switched on away 2.75 h ago.
	st.DB.Exec(`UPDATE rx_places SET seen=? WHERE receiver='m'`, now-11000)
	status(t, st, "m", away, 9900)
	ps, _ := st.Places(ctx, "m")
	if len(ps) != 2 || ps[0].Until != ps[1].Since || ps[1].Lat != away[0] {
		t.Fatalf("places %+v", ps)
	}
	if d := ps[1].Since - (now - 9900); d < 0 || d > 2 {
		t.Errorf("new place starts %d s from switch-on", d)
	}
	offsets(t, st, e)
	r, _ := st.Receiver("m")
	if *r.Lat != away[0] {
		t.Error("current position did not follow")
	}
	if err := st.RemovePlace("m", ps[1].Since); err != nil {
		t.Fatal(err)
	}
	if r, _ = st.Receiver("m"); math.Abs(*r.Lat-home[0]) > 0.01 {
		t.Error("removing the newest place did not bring the position back")
	}
}

// A database from before places were kept opens with one place per receiver.
func TestPlacesMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	status(t, st, "a", home, 0)
	st.DB.Exec(`DROP TABLE rx_places`)
	st.Close()
	if st, err = store.Open(path); err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if ps, _ := st.Places(context.Background(), "a"); len(ps) != 1 || ps[0].Since != 0 || ps[0].Lat != home[0] {
		t.Fatalf("places %+v", ps)
	}
}

// Receivers side by side are one place, and one receiver moved about is several.
func TestPlacesCountNotReceivers(t *testing.T) {
	st, e, now := setup(t)
	ctx := context.Background()
	third := [2]float64{49.05, -124.45}
	for _, p := range []struct {
		since int64
		pos   [2]float64
	}{{now - 10000, away}, {now - 5000, third}} {
		if err := st.SetPlace("m", p.since, p.pos[0], p.pos[1], 0); err != nil {
			t.Fatal(err)
		}
	}
	places := func() store.Node {
		t.Helper()
		if err := e.EstimateNode(ctx, "pk:NODE"); err != nil {
			t.Fatal(err)
		}
		n, _ := st.Node(ctx, "pk:NODE")
		return n
	}
	band := places()
	if band.EstRx != 2 {
		t.Errorf("3 receivers at 2 places counted as %d places", band.EstRx)
	}
	// Three receivers heard each packet, but from two places: no point fix.
	e.fixEvents(ctx)
	evs, _ := st.Events(ctx, "pk:NODE", 3, 5, false)
	if len(evs) == 0 || evs[0].FixLat != nil {
		t.Errorf("a packet heard from two places got a fix: %+v", evs)
	}
	if g, err := e.EventGeometry(ctx, evs[0].ID); err != nil || g.Fix != nil || g.Note == "" {
		t.Errorf("geometry %+v, %v", g, err)
	}
	for i := int64(0); i < 100; i++ {
		hear(t, st, "pk:NODE", nodeP, now-4900+i*30, map[string][2]float64{"a": home, "b": home, "m": third})
	}
	spot := places()
	if spot.EstRx != 3 {
		t.Errorf("home, away and third counted as %d places", spot.EstRx)
	}
	if d := geo.Distance(*spot.EstLat, *spot.EstLon, nodeP[0], nodeP[1]); d > 1000 || *spot.EstRadiusM > *band.EstRadiusM/4 {
		t.Errorf("three places: %.0f m off, radius %.0f m (two places: %.0f m)", d, *spot.EstRadiusM, *band.EstRadiusM)
	}
}
