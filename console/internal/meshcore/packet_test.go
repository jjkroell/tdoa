package meshcore

import (
	"encoding/binary"
	"encoding/hex"
	"strings"
	"testing"
)

func advert(pub []byte, name string, lat, lon float64) []byte {
	pl := append([]byte{}, pub...)
	pl = append(pl, 1, 2, 3, 4)
	pl = append(pl, make([]byte, 64)...)
	pl = append(pl, 0x02|0x10|0x80)
	var ll [8]byte
	binary.LittleEndian.PutUint32(ll[:], uint32(int32(lat*1e6)))
	binary.LittleEndian.PutUint32(ll[4:], uint32(int32(lon*1e6)))
	pl = append(pl, ll[:]...)
	return append(pl, []byte(name)...)
}

func TestFloodWithTwoByteHops(t *testing.T) {
	// FLOOD GRP_TXT, hash size 2, two hops.
	raw := []byte{0x05<<2 | RouteFlood, 0x40 | 2, 0xAA, 0xBB, 0xCC, 0xDD, 1, 2, 3}
	p, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if p.HashSize != 2 || len(p.Path) != 2 || p.TxPrefix != "CCDD" || p.TxBytes != 2 {
		t.Fatalf("got %+v", p)
	}
}

func TestZeroHopAdvertNamesOriginator(t *testing.T) {
	pub := make([]byte, 32)
	for i := range pub {
		pub[i] = byte(i + 1)
	}
	raw := append([]byte{PayloadAdvert<<2 | RouteFlood, 0}, advert(pub, "Hill Rpt", 49.25, -123.1)...)
	p, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if p.TxBytes != 32 || p.TxPrefix != strings.ToUpper(hex.EncodeToString(pub)) {
		t.Fatalf("tx = %q/%d", p.TxPrefix, p.TxBytes)
	}
	a := p.Advert
	if a == nil || a.Name != "Hill Rpt" || a.Role != "repeater" || !a.HasLocation || a.Lat != 49.25 || a.Lon != -123.1 {
		t.Fatalf("advert %+v", a)
	}
}

func TestDirectHasNoTransmitter(t *testing.T) {
	p, err := Parse([]byte{0x02<<2 | RouteDirect, 1, 0xAB, 9, 9})
	if err != nil {
		t.Fatal(err)
	}
	if p.TxBytes != 0 {
		t.Fatalf("direct packet got a transmitter %q", p.TxPrefix)
	}
}

func TestTransportFloodAndBadInput(t *testing.T) {
	p, err := Parse([]byte{0x05<<2 | RouteTransportFlood, 1, 2, 3, 4, 0x81, 0x12, 0x34, 0x56, 0})
	if err != nil || p.TxPrefix != "123456" || p.TxBytes != 3 {
		t.Fatalf("transport flood: %+v %v", p, err)
	}
	for _, bad := range [][]byte{nil, {1}, {RouteFlood, 0xC1, 1, 2, 3, 4}, {RouteFlood, 5, 1}} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("Parse(%x) succeeded", bad)
		}
	}
}
