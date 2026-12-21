package ingest

import (
	"context"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tdoaweb/internal/store"
)

func open(t *testing.T) *store.Store {
	st, err := store.Open(filepath.Join(t.TempDir(), "d", "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func pkt(id string, sec, ns int64, raw string) []byte {
	return []byte(fmt.Sprintf(`{"t":"pkt","id":%q,"sec":%d,"ns":%d,"hsec":%d,"hns":%d,"per":16000000,"fe":1,"snr":5,"rssi":-90,"tc":20,"raw":%q}`,
		id, sec, ns, sec, ns-40_000_000+1e9*0, raw))
}

func TestGroupsCopiesAcrossReceivers(t *testing.T) {
	st := open(t)
	in := New(st)
	sec := time.Now().Unix()
	raw := "1542ABCD1234AABBCC" // FLOOD GRP_TXT, 2-byte hashes, 2 hops: last hop 1234
	if err := in.Handle("t", "rxA", pkt("rxA", sec, 500_000_000, raw), false); err != nil {
		t.Fatal(err)
	}
	in.Handle("t", "rxB", pkt("rxB", sec, 500_030_000, raw), false)
	in.Handle("t", "rxB", pkt("rxB", sec, 500_030_000, raw), false) // QoS 1 duplicate
	in.Handle("t", "rxC", pkt("rxC", sec, 900_000_000, raw), false) // same bytes 0.4 s later: a different transmission
	in.Flush(true)
	evs, err := st.Events(context.Background(), "", 1, 10, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 2 {
		t.Fatalf("want 2 events, got %d", len(evs))
	}
	var two *store.EventRow
	for i := range evs {
		if evs[i].NRx == 2 {
			two = &evs[i]
		}
	}
	if two == nil || two.Node != "pfx:1234" || two.Arrivals[1].RelNs != 30_000 {
		t.Fatalf("grouped event wrong: %+v", evs)
	}
	// A late copy joins the saved event.
	in.Handle("t", "rxD", pkt("rxD", sec, 500_010_000, raw), false)
	evs, _ = st.Events(context.Background(), "pfx:1234", 3, 10, false)
	if len(evs) != 1 || evs[0].NRx != 3 {
		t.Fatalf("late arrival not joined: %+v", evs)
	}
}

func TestRejects(t *testing.T) {
	in := New(open(t))
	sec := time.Now().Unix()
	for name, c := range map[string]struct {
		topic string
		line  []byte
	}{
		"topic mismatch": {"rxB", pkt("rxA", sec, 1, "1500AA")},
		"bad id":         {"", pkt("rx/A", sec, 1, "1500AA")},
		"sim id":         {"sim-1", pkt("sim-1", sec, 1, "1500AA")},
		"future":         {"rxA", pkt("rxA", sec+3600, 1, "1500AA")},
		"bad ns":         {"rxA", pkt("rxA", sec, 2e9, "1500AA")},
		"not hex":        {"rxA", pkt("rxA", sec, 1, "15ZZAA")},
		"junk":           {"rxA", []byte("hello")},
	} {
		if err := in.Handle("t", c.topic, c.line, false); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestStatusSetsPositionUnlessFixed(t *testing.T) {
	st := open(t)
	in := New(st)
	line := []byte(`{"t":"status","id":"rxA","fw":"0.1.1","hw":"L1","hz":16000000,"locked":true,"fix":true,"sats":9,"lat":49.1,"lon":-123.5,"alt":10,"lastper":15999831}`)
	if err := in.Handle("t", "rxA", line, false); err != nil {
		t.Fatal(err)
	}
	r, _ := st.Receiver("rxA")
	if r.Lat == nil || *r.Lat != 49.1 || r.ClockPPM == nil || *r.ClockPPM > -10 || *r.ClockPPM < -11 {
		t.Fatalf("status not applied: %+v", r)
	}
	fixed, lat, lon := true, 49.2, -123.6
	st.EditReceiver("rxA", store.ReceiverEdit{PosFixed: &fixed, Lat: &lat, Lon: &lon})
	in.Handle("t", "rxA", line, false)
	r, _ = st.Receiver("rxA")
	if *r.Lat != 49.2 {
		t.Fatalf("GPS overwrote a fixed position: %v", *r.Lat)
	}
}

func TestPrefixNodeMergesWhenAdvertArrives(t *testing.T) {
	st := open(t)
	in := New(st)
	sec := time.Now().Unix()
	// A relay through hop AB12 heard by two receivers, before any advert.
	relay := "1541AB12" + "00112233"
	in.Handle("t", "rxA", pkt("rxA", sec, 100_000_000, relay), false)
	in.Handle("t", "rxB", pkt("rxB", sec, 100_020_000, relay), false)
	in.Flush(true)
	if _, err := st.Node(context.Background(), "pfx:AB12"); err != nil {
		t.Fatalf("prefix node missing: %v", err)
	}
	// Then the zero-hop advert from AB12…
	pub := "AB12" + strings.Repeat("CD", 30)
	adv := "1100" + pub + "01020304" + strings.Repeat("00", 64) + "82" + hex.EncodeToString([]byte("Hill"))
	in.Handle("t", "rxA", pkt("rxA", sec, 300_000_000, adv), false)
	in.Flush(true)
	if _, err := st.Node(context.Background(), "pfx:AB12"); err == nil {
		t.Fatal("prefix node still there after the advert")
	}
	n, err := st.Node(context.Background(), "pk:"+pub)
	if err != nil || n.Events != 2 || n.Multi != 1 || n.Name != "Hill" {
		t.Fatalf("merged node wrong: %+v %v", n, err)
	}
	evs, _ := st.Events(context.Background(), "pk:"+pub, 2, 10, false)
	if len(evs) != 1 {
		t.Fatalf("relay event not re-pointed: %d", len(evs))
	}
}
