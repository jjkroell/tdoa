// Package sim makes believable receiver traffic so the whole pipeline (ingest,
// grouping, calibration, solver, map) can be exercised before enough real
// receivers exist. Everything it makes is flagged sim and kept apart from
// real data; ids start with "sim-", which real receivers may not use.
//
// Receiver sites are public summits and points, not anyone's home. Node
// positions are random.
package sim

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	mrand "math/rand"
	"strings"
	"sync"
	"time"

	"tdoaweb/internal/geo"
	"tdoaweb/internal/ingest"
	"tdoaweb/internal/store"
)

type site struct {
	id, name string
	lat, lon float64
	offset   float64 // the receiver's own fixed delay, ns (what calibration should find)
}

var sites = []site{
	{"sim-benson", "SIM Mt Benson", 49.1527, -124.0582, 0},
	{"sim-gardner", "SIM Mt Gardner", 49.3847, -123.3906, 0},
	{"sim-galiano", "SIM Mt Galiano", 48.9405, -123.4545, 0},
	{"sim-seymour", "SIM Mt Seymour", 49.3667, -122.9447, 0},
	{"sim-texada", "SIM Mt Shepherd", 49.6876, -124.4278, 0},
	{"sim-prevost", "SIM Mt Prevost", 48.8268, -123.7647, 0},
}

var names = []string{"Kestrel", "Osprey", "Heron", "Cormorant", "Raven", "Merlin", "Puffin", "Grebe", "Loon",
	"Harrier", "Plover", "Murrelet", "Dipper", "Shrike", "Tern", "Auklet", "Waxwing", "Bittern", "Curlew", "Sanderling"}

// Node is a simulated transmitter; its true position is known here only.
type Node struct {
	Key       string  `json:"key"`
	Name      string  `json:"name"`
	Lat       float64 `json:"lat"`
	Lon       float64 `json:"lon"`
	Reference bool    `json:"reference"`
	Repeater  bool    `json:"repeater"`
	Pub       []byte  `json:"-"`
	Rate      float64 `json:"-"` // transmissions per minute
	nextAdv   time.Time
}

// saved is what survives a restart (kept in the settings table, sim only).
type saved struct {
	Nodes   []savedNode `json:"nodes"`
	Offsets []float64   `json:"offsets"`
}

type savedNode struct {
	Node
	Pub  []byte  `json:"pub"`
	Rate float64 `json:"rate"`
}

func (s *Sim) save() {
	var sv saved
	for _, n := range s.nodes {
		sv.Nodes = append(sv.Nodes, savedNode{Node: *n, Pub: n.Pub, Rate: n.Rate})
	}
	for _, st := range sites {
		sv.Offsets = append(sv.Offsets, st.offset)
	}
	b, _ := json.Marshal(sv)
	s.st.SetSetting("sim.state", string(b))
}

func (s *Sim) load() bool {
	var sv saved
	if json.Unmarshal([]byte(s.st.Setting("sim.state", "")), &sv) != nil || len(sv.Nodes) == 0 || len(sv.Offsets) != len(sites) {
		return false
	}
	s.nodes = nil
	for _, n := range sv.Nodes {
		nd := n.Node
		nd.Pub, nd.Rate = n.Pub, n.Rate
		s.nodes = append(s.nodes, &nd)
	}
	for i := range sites {
		sites[i].offset = sv.Offsets[i]
	}
	return true
}

// Resume restarts the simulator after a restart if it was running.
func (s *Sim) Resume() {
	if s.st.Setting("sim.running", "") == "1" {
		s.Start(16)
	}
}

// Sim runs while started.
type Sim struct {
	in *ingest.Ingest
	st *store.Store

	mu      sync.Mutex
	cancel  context.CancelFunc
	nodes   []*Node
	started time.Time
	sent    int64
}

func New(in *ingest.Ingest, st *store.Store) *Sim { return &Sim{in: in, st: st} }

// Running reports whether the simulator is on.
func (s *Sim) Running() (bool, time.Time, int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cancel != nil, s.started, s.sent
}

// Truth returns the simulated nodes, true positions included.
func (s *Sim) Truth() []Node {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Node, 0, len(s.nodes))
	for _, n := range s.nodes {
		out = append(out, *n)
	}
	return out
}

// Start begins making traffic. nodes is how many transmitters to invent.
func (s *Sim) Start(nodes int) {
	s.mu.Lock()
	if s.cancel != nil {
		s.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel, s.started, s.sent = cancel, time.Now(), 0
	r := mrand.New(mrand.NewSource(time.Now().UnixNano()))
	if len(s.nodes) == 0 && !s.load() {
		for i := range sites {
			sites[i].offset = (r.Float64()*2 - 1) * 3000 // up to ±3 µs of cable, radio and firmware delay
		}
		s.nodes = invent(r, nodes)
		s.save()
	}
	s.st.SetSetting("sim.running", "1")
	s.mu.Unlock()
	go s.run(ctx, r)
}

// Stop halts traffic (data stays until purged).
func (s *Sim) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
	s.st.SetSetting("sim.running", "0")
}

// Halt stops traffic for a shutdown but leaves it marked running, so the
// next start resumes it.
func (s *Sim) Halt() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
}

// Forget drops the invented nodes (after a purge) so a restart invents new ones.
func (s *Sim) Forget() {
	s.mu.Lock()
	s.nodes = nil
	s.st.SetSetting("sim.state", "")
	s.mu.Unlock()
}

func invent(r *mrand.Rand, n int) []*Node {
	// Inside the receivers' rough hull, a little beyond.
	var out []*Node
	for i := 0; i < n; i++ {
		a, b := sites[r.Intn(len(sites))], sites[r.Intn(len(sites))]
		t := r.Float64()
		lat := a.lat + (b.lat-a.lat)*t + r.NormFloat64()*0.08
		lon := a.lon + (b.lon-a.lon)*t + r.NormFloat64()*0.12
		pub := make([]byte, 32)
		rand.Read(pub)
		nd := &Node{
			Name: "SIM " + names[i%len(names)], Lat: lat, Lon: lon, Pub: pub,
			Key:       "pk:" + strings.ToUpper(hex.EncodeToString(pub)),
			Reference: i < 4, Repeater: i%5 != 4,
			Rate: 0.5 + r.Float64()*3,
		}
		if i >= len(names) {
			nd.Name = fmt.Sprintf("SIM Node %d", i+1)
		}
		out = append(out, nd)
	}
	return out
}

func (s *Sim) run(ctx context.Context, r *mrand.Rand) {
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	lastStatus := time.Time{}
	refsMarked := false
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			if now.Sub(lastStatus) > 30*time.Second {
				lastStatus = now
				for _, st := range sites {
					s.statusLine(st, r)
				}
			}
			s.mu.Lock()
			nodes := s.nodes
			s.mu.Unlock()
			for _, n := range nodes {
				if now.After(n.nextAdv) {
					n.nextAdv = now.Add(time.Duration(60+r.Intn(120)) * time.Second)
					s.transmit(n, r, true)
				} else if n.Repeater && r.Float64() < n.Rate/300 { // per 200 ms tick
					s.transmit(n, r, false)
				}
			}
			if !refsMarked && now.Sub(s.started) > 8*time.Second {
				refsMarked = true
				for _, n := range nodes {
					if n.Reference {
						la, lo := n.Lat, n.Lon
						s.st.SetReference(n.Key, true, &la, &lo, "simulated reference")
					}
				}
			}
		}
	}
}

func (s *Sim) statusLine(st site, r *mrand.Rand) {
	ppm := -12 + r.Float64()*8
	line := fmt.Sprintf(`{"t":"status","id":%q,"fw":"sim","hw":"Simulated receiver","hz":16000000,"radio":"909.0,62.5,7,5","locked":true,"fix":true,"sats":%d,"hdop":0.9,"lat":%.7f,"lon":%.7f,"alt":%.1f,"lastper":%d}`,
		st.id, 9+r.Intn(6), st.lat, st.lon, 400+r.Float64()*600, int64(16e6*(1+ppm/1e6)))
	s.in.Handle("sim", st.id, []byte(line), true)
}

// transmit makes one RF transmission by n and delivers it to each receiver
// that would hear it.
func (s *Sim) transmit(n *Node, r *mrand.Rand, advert bool) {
	var raw []byte
	if advert {
		raw = append([]byte{0x04<<2 | 0x01, 0x00}, n.Pub...)
		var ts [4]byte
		binary.LittleEndian.PutUint32(ts[:], uint32(time.Now().Unix()))
		raw = append(raw, ts[:]...)
		sig := make([]byte, 64)
		rand.Read(sig)
		raw = append(raw, sig...)
		flags := byte(0x80)
		if n.Repeater {
			flags |= 0x02
		} else {
			flags |= 0x01
		}
		if n.Reference {
			flags |= 0x10
		}
		raw = append(raw, flags)
		if n.Reference {
			var ll [8]byte
			binary.LittleEndian.PutUint32(ll[:], uint32(int32(n.Lat*1e6)))
			binary.LittleEndian.PutUint32(ll[4:], uint32(int32(n.Lon*1e6)))
			raw = append(raw, ll[:]...)
		}
		raw = append(raw, []byte(n.Name)...)
	} else {
		hops := 1 + r.Intn(4)
		raw = []byte{0x05<<2 | 0x01, 0x40 | byte(hops)}
		for h := 0; h < hops-1; h++ {
			raw = append(raw, byte(r.Intn(256)), byte(r.Intn(256)))
		}
		raw = append(raw, n.Pub[0], n.Pub[1])
		pl := make([]byte, 20+r.Intn(60))
		rand.Read(pl)
		raw = append(raw, pl...)
	}
	rawHex := strings.ToUpper(hex.EncodeToString(raw))
	// Air time at SF7/62.5 kHz is a few hundred ms; stamp the end of packet.
	t0 := time.Now().UnixNano()
	air := int64(float64(len(raw))*2.1e6) + 25e6
	heard := 0
	for _, st := range sites {
		d := geo.Distance(n.Lat, n.Lon, st.lat, st.lon)
		p := 0.97
		if d > 20000 {
			p = 0.97 * math.Max(0, 1-(d-20000)/50000)
		}
		if r.Float64() > p {
			continue
		}
		heard++
		t := float64(t0) + d/geo.C + st.offset + r.NormFloat64()*1500
		if r.Float64() < 0.07 {
			t += 25000 + r.Float64()*10000 // the "second lump"
		}
		te := int64(t)
		th := te - air
		snr := 12 - d/5000 + r.NormFloat64()*2
		line := fmt.Sprintf(`{"t":"pkt","id":%q,"sec":%d,"ns":%d,"per":16000000,"hsec":%d,"hns":%d,"fe":%.1f,"snr":%.2f,"rssi":%.1f,"tc":%.1f,"raw":%q}`,
			st.id, te/1e9, te%1e9, th/1e9, th%1e9, r.NormFloat64()*800, snr, -60-d/1000, 8+r.Float64()*10, rawHex)
		delay := time.Duration(30+r.Intn(1500)) * time.Millisecond // network
		id := st.id
		go func() {
			time.Sleep(delay)
			s.in.Handle("sim", id, []byte(line), true)
		}()
	}
	s.mu.Lock()
	s.sent++
	s.mu.Unlock()
}
