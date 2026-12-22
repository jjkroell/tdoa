package sim

import (
	"encoding/json"
	mrand "math/rand"
	"path/filepath"
	"testing"

	"tdoaweb/internal/geo"
	"tdoaweb/internal/ingest"
	"tdoaweb/internal/store"
)

// A state saved before the central Island group keeps its nodes where they
// were and gains the Parksville receiver's offset and the Island nodes.
func TestTopUpKeepsSavedNodes(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	r := mrand.New(mrand.NewSource(1))
	old := append(invent(r, 16), inventLM(r)...)
	var sv saved
	for _, n := range old {
		sv.Nodes = append(sv.Nodes, savedNode{Node: *n, Pub: n.Pub, Rate: n.Rate})
	}
	for range sites[:len(sites)-1] { // saved before Parksville existed
		sv.Offsets = append(sv.Offsets, 1234)
	}
	b, _ := json.Marshal(sv)
	st.SetSetting("sim.state", string(b))

	s := New(ingest.New(st), st)
	n, ok := s.loadN()
	if !ok || n != len(sites)-1 {
		t.Fatalf("loadN = %d, %v", n, ok)
	}
	if !s.topUp(r, n) {
		t.Fatal("topUp changed nothing")
	}
	if len(s.nodes) != len(old)+len(ciNames) {
		t.Fatalf("%d nodes, want %d", len(s.nodes), len(old)+len(ciNames))
	}
	for i, o := range old {
		if s.nodes[i].Key != o.Key || s.nodes[i].Lat != o.Lat || s.nodes[i].Lon != o.Lon {
			t.Fatalf("node %d moved", i)
		}
	}
	if sites[len(sites)-1].offset == 0 || sites[0].offset != 1234 {
		t.Fatal("offsets not topped up as expected")
	}
	refs := 0
	for _, nd := range s.nodes[len(old):] {
		if !nd.CI {
			t.Fatal("new node not marked CI")
		}
		if nd.Reference {
			refs++
		}
		// Within ~15 km of Parksville or Nanaimo's area (Nanaimo–Qualicum–Ladysmith).
		if geo.Distance(nd.Lat, nd.Lon, 49.2, -124.1) > 45000 {
			t.Errorf("%s is %.0f km from central Island", nd.Name, geo.Distance(nd.Lat, nd.Lon, 49.2, -124.1)/1000)
		}
	}
	if refs != 1 {
		t.Errorf("%d CI references, want 1", refs)
	}
	if s.topUp(r, len(sites)) {
		t.Error("second topUp changed something")
	}
}
