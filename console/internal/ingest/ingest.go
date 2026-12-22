// Package ingest takes receiver lines (from MQTT, or the simulator), checks
// them, groups the same transmission heard at several receivers into one
// event, and stores it.
package ingest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"regexp"
	"strings"
	"sync"
	"time"

	"tdoaweb/internal/meshcore"
	"tdoaweb/internal/store"
)

const (
	maxLine = 4096
	// Hold a transmission this long after its first copy arrives before
	// saving, so copies from other receivers can join it.
	hold = 4 * time.Second
	// Copies of the same bytes whose stamps differ by more than this are
	// different transmissions (a 300 km path is 1 ms).
	sameTx = 5 * time.Millisecond
	// Late copies (a forwarder catching up after an outage) still join a
	// saved event for this long.
	lateWindow = 15 * time.Minute
)

var idRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,32}$`)

// ValidID reports whether s is a usable receiver id.
func ValidID(s string) bool { return idRe.MatchString(s) }

// Line is one receiver JSON line; only the fields used are listed.
type Line struct {
	T      string   `json:"t"`
	ID     string   `json:"id"`
	Sec    int64    `json:"sec"`
	Ns     int64    `json:"ns"`
	HSec   *int64   `json:"hsec"`
	HNs    *int64   `json:"hns"`
	Per    int64    `json:"per"`
	FE     float64  `json:"fe"`
	SNR    float64  `json:"snr"`
	RSSI   float64  `json:"rssi"`
	TC     float64  `json:"tc"`
	Raw    string   `json:"raw"`
	FW     string   `json:"fw"`
	HW     string   `json:"hw"`
	HZ     float64  `json:"hz"`
	Locked bool     `json:"locked"`
	Fix    bool     `json:"fix"`
	Sats   int      `json:"sats"`
	Lat    *float64 `json:"lat"`
	Lon    *float64 `json:"lon"`
	Alt    *float64 `json:"alt"`
	Last   float64  `json:"lastper"`
}

// Live is something worth pushing to open browsers.
type Live struct {
	Type string `json:"type"` // "event", "status", "late"
	Sim  bool   `json:"sim"`
	Data any    `json:"data"`
}

type group struct {
	hash    [32]byte
	raw     []byte
	first   time.Time
	tNs     int64
	sim     bool
	arr     []store.Arrival
	pkt     *meshcore.Packet
	srcSeen map[string]bool
}

type recent struct {
	id   int64
	tNs  int64
	seen time.Time
	sim  bool
}

// Ingest is safe for concurrent use.
type Ingest struct {
	st *store.Store
	// UseHeader selects the header stamp instead of the end-of-packet stamp.
	UseHeader func() bool
	OnLive    func(Live)

	mu      sync.Mutex
	saveMu  sync.Mutex // held while saving; DropSim takes it so no save is half done
	pending map[[32]byte][]*group
	saved   map[[32]byte][]recent

	Stats struct {
		sync.Mutex
		Lines, Packets, Status, Rejected, Events, Late int64
		LastReject                                     string
		// RxPackets counts accepted packet lines per receiver id (for metrics).
		RxPackets map[string]int64
	}
}

func New(st *store.Store) *Ingest {
	in := &Ingest{st: st, pending: map[[32]byte][]*group{}, saved: map[[32]byte][]recent{},
		UseHeader: func() bool { return false }, OnLive: func(Live) {}}
	return in
}

func (in *Ingest) reject(why string) error {
	in.Stats.Lock()
	in.Stats.Rejected++
	in.Stats.LastReject = why
	in.Stats.Unlock()
	return errors.New(why)
}

// Handle takes one line. topicID is the receiver id from the MQTT topic (the
// broker only lets a receiver publish under its own); the line must agree.
func (in *Ingest) Handle(source, topicID string, b []byte, sim bool) error {
	in.Stats.Lock()
	in.Stats.Lines++
	in.Stats.Unlock()
	if len(b) > maxLine {
		return in.reject("line too long")
	}
	var l Line
	if err := json.Unmarshal(b, &l); err != nil {
		return in.reject("not JSON")
	}
	if !ValidID(l.ID) || (topicID != "" && l.ID != topicID) {
		return in.reject(fmt.Sprintf("receiver id %q does not match topic %q", trunc(l.ID), trunc(topicID)))
	}
	if !sim && strings.HasPrefix(l.ID, "sim-") {
		return in.reject("sim- ids are reserved for the simulator")
	}
	switch l.T {
	case "pkt":
		err := in.packet(source, &l, sim)
		if err == nil {
			in.countRx(l.ID)
		}
		return err
	case "status":
		return in.status(source, &l, b, sim)
	}
	return in.reject("unknown line type")
}

// countRx adds one accepted packet to a receiver's count. Ids are checked and
// only enabled receivers get through the broker, so the map stays small; it is
// capped anyway.
func (in *Ingest) countRx(id string) {
	in.Stats.Lock()
	defer in.Stats.Unlock()
	if in.Stats.RxPackets == nil {
		in.Stats.RxPackets = map[string]int64{}
	}
	if _, ok := in.Stats.RxPackets[id]; ok || len(in.Stats.RxPackets) < 1000 {
		in.Stats.RxPackets[id]++
	}
}

func trunc(s string) string {
	if len(s) > 40 {
		return s[:40] + "…"
	}
	return s
}

func (in *Ingest) status(source string, l *Line, b []byte, sim bool) error {
	st := store.ReceiverStatus{HW: trunc(l.HW), FW: trunc(l.FW), Locked: l.Locked, Sats: l.Sats, JSON: string(b)}
	if l.Fix && l.Lat != nil && l.Lon != nil && math.Abs(*l.Lat) <= 90 && math.Abs(*l.Lon) <= 180 && !(*l.Lat == 0 && *l.Lon == 0) {
		st.HasPos, st.Lat, st.Lon = true, *l.Lat, *l.Lon
		if l.Alt != nil && math.Abs(*l.Alt) < 9000 {
			st.Alt = *l.Alt
		}
	}
	if l.HZ > 0 && l.Last > 0 && math.Abs(l.Last-l.HZ)/l.HZ < 1e-3 {
		ppm := (l.Last - l.HZ) / l.HZ * 1e6
		st.ClockPPM = &ppm
	}
	var extra struct {
		TC *float64 `json:"tc"` // absent from older and simulated receivers
	}
	if json.Unmarshal(b, &extra) == nil && extra.TC != nil && *extra.TC > -60 && *extra.TC < 130 {
		st.TempC = extra.TC
	}
	if err := in.st.UpdateReceiverStatus(l.ID, source, sim, st); err != nil {
		return err
	}
	in.Stats.Lock()
	in.Stats.Status++
	in.Stats.Unlock()
	in.OnLive(Live{Type: "status", Sim: sim, Data: map[string]any{"id": l.ID, "locked": l.Locked, "sats": l.Sats}})
	return nil
}

func (in *Ingest) packet(source string, l *Line, sim bool) error {
	if l.Ns < 0 || l.Ns >= 1e9 || len(l.Raw) < 4 || len(l.Raw) > 512 || len(l.Raw)%2 != 0 {
		return in.reject("bad packet fields")
	}
	raw, err := hex.DecodeString(l.Raw)
	if err != nil {
		return in.reject("raw is not hex")
	}
	now := time.Now()
	if l.Sec > now.Unix()+60 || l.Sec < now.Unix()-7*86400 {
		return in.reject("timestamp outside the last 7 days")
	}
	a := store.Arrival{Receiver: l.ID, TNs: l.Sec*1e9 + l.Ns, Per: l.Per, FE: l.FE, SNR: l.SNR, RSSI: l.RSSI, TC: l.TC}
	if l.HSec != nil && l.HNs != nil && *l.HNs >= 0 && *l.HNs < 1e9 {
		h := *l.HSec*1e9 + *l.HNs
		if d := a.TNs - h; d >= 0 && d < 10e9 {
			// t_ns is the stamp the solver uses; h_ns keeps the other one.
			if in.UseHeader() {
				end := a.TNs
				a.TNs, a.HNs = h, &end
			} else {
				a.HNs = &h
			}
		}
	}
	if err := in.st.TouchReceiver(l.ID, source, sim); err != nil {
		return err
	}
	in.Stats.Lock()
	in.Stats.Packets++
	in.Stats.Unlock()

	h := sha256.Sum256(raw)
	in.mu.Lock()
	defer in.mu.Unlock()
	// A late copy of something already saved?
	for _, r := range in.saved[h] {
		if r.sim == sim && abs64(r.tNs-a.TNs) < int64(sameTx) {
			ok, err := in.st.AddArrival(r.id, a, raw)
			if err == nil && ok {
				in.Stats.Lock()
				in.Stats.Late++
				in.Stats.Unlock()
				in.OnLive(Live{Type: "late", Sim: sim, Data: map[string]any{"id": r.id, "rx": l.ID}})
			}
			return err
		}
	}
	for _, g := range in.pending[h] {
		if g.sim == sim && abs64(g.tNs-a.TNs) < int64(sameTx) {
			if g.srcSeen[l.ID] {
				return nil // duplicate from the same receiver (QoS 1 redelivery)
			}
			g.srcSeen[l.ID] = true
			g.arr = append(g.arr, a)
			if a.TNs < g.tNs {
				g.tNs = a.TNs
			}
			return nil
		}
	}
	p, err := meshcore.Parse(raw)
	if err != nil {
		p = nil // still keep timing; it just has no transmitter
	}
	g := &group{hash: h, raw: raw, first: now, tNs: a.TNs, sim: sim, arr: []store.Arrival{a}, pkt: p, srcSeen: map[string]bool{l.ID: true}}
	in.pending[h] = append(in.pending[h], g)
	return nil
}

func abs64(x int64) int64 {
	if x < 0 {
		return -x
	}
	return x
}

// Flush saves groups older than the hold time. Call it every second.
func (in *Ingest) Flush(force bool) {
	now := time.Now()
	var ready []*group
	in.mu.Lock()
	for h, gs := range in.pending {
		keep := gs[:0]
		for _, g := range gs {
			if force || now.Sub(g.first) >= hold {
				ready = append(ready, g)
			} else {
				keep = append(keep, g)
			}
		}
		if len(keep) == 0 {
			delete(in.pending, h)
		} else {
			in.pending[h] = keep
		}
	}
	for h, rs := range in.saved {
		keep := rs[:0]
		for _, r := range rs {
			if now.Sub(r.seen) < lateWindow {
				keep = append(keep, r)
			}
		}
		if len(keep) == 0 {
			delete(in.saved, h)
		} else {
			in.saved[h] = keep
		}
	}
	in.mu.Unlock()

	in.saveMu.Lock()
	defer in.saveMu.Unlock()
	for _, g := range ready {
		id, err := in.save(g)
		if err != nil {
			log.Printf("ingest: save: %v", err)
			continue
		}
		in.mu.Lock()
		in.saved[g.hash] = append(in.saved[g.hash], recent{id: id, tNs: g.tNs, seen: now, sim: g.sim})
		in.mu.Unlock()
	}
}

func (in *Ingest) save(g *group) (int64, error) {
	ev := store.NewEvent{TNs: g.tNs, Len: len(g.raw), Sim: g.sim, Raw: g.raw, Arrivals: g.arr, PayloadType: -1, Route: -1}
	name := ""
	if p := g.pkt; p != nil {
		ev.PayloadType, ev.Route = p.PayloadType, p.Route
		if a := p.Advert; a != nil && len(a.PubKey) == 64 {
			in.st.RecordAdvert(a.PubKey, a.Name, a.Role, a.HasLocation, a.Lat, a.Lon, g.tNs/1e9, g.sim)
		}
		switch {
		case p.TxBytes == 32:
			ev.Node, ev.Prefix, ev.IDBytes = "pk:"+p.TxPrefix, p.TxPrefix[:6], 32
		case p.TxBytes >= 2:
			// A 2-3 byte prefix that matches exactly one advertised key is
			// treated as that node. One byte (256 values) is never enough.
			if k := in.st.ResolvePrefix(p.TxPrefix); k != "" {
				ev.Node = "pk:" + k
			} else {
				ev.Node = "pfx:" + p.TxPrefix
			}
			ev.Prefix, ev.IDBytes = p.TxPrefix, p.TxBytes
		case p.TxBytes == 1:
			ev.Node, ev.Prefix, ev.IDBytes = "pfx:"+p.TxPrefix, p.TxPrefix, 1
		}
		if p.Advert != nil {
			name = p.Advert.Name
		}
	}
	id, err := in.st.SaveEvent(ev)
	if err != nil {
		return 0, err
	}
	if p := g.pkt; p != nil && p.Advert != nil && len(p.Advert.PubKey) == 64 {
		in.st.MergePrefixNodes(p.Advert.PubKey, g.sim)
	}
	in.Stats.Lock()
	in.Stats.Events++
	in.Stats.Unlock()
	arr := make([]map[string]any, 0, len(g.arr))
	for _, a := range g.arr {
		arr = append(arr, map[string]any{"rx": a.Receiver, "relNs": a.TNs - g.tNs, "snr": a.SNR})
	}
	in.OnLive(Live{Type: "event", Sim: g.sim, Data: map[string]any{
		"id": id, "tNs": g.tNs, "node": ev.Node, "name": name, "payloadType": ev.PayloadType,
		"type": meshcore.PayloadName(ev.PayloadType), "nRx": len(g.arr), "arrivals": arr,
	}})
	return id, nil
}

// DropSim forgets simulated transmissions still waiting to be saved, and the
// recent ones a late arrival could still join. Call it after the simulator has
// stopped and before sim data is deleted, so nothing lands after the delete.
// It waits for a save already under way.
func (in *Ingest) DropSim() {
	in.saveMu.Lock()
	defer in.saveMu.Unlock()
	in.mu.Lock()
	defer in.mu.Unlock()
	for h, gs := range in.pending {
		keep := gs[:0]
		for _, g := range gs {
			if !g.sim {
				keep = append(keep, g)
			}
		}
		if len(keep) == 0 {
			delete(in.pending, h)
		} else {
			in.pending[h] = keep
		}
	}
	for h, rs := range in.saved {
		keep := rs[:0]
		for _, r := range rs {
			if !r.sim {
				keep = append(keep, r)
			}
		}
		if len(keep) == 0 {
			delete(in.saved, h)
		} else {
			in.saved[h] = keep
		}
	}
}

// Pending reports how many transmissions are waiting to be saved.
func (in *Ingest) Pending() int {
	in.mu.Lock()
	defer in.mu.Unlock()
	n := 0
	for _, gs := range in.pending {
		n += len(gs)
	}
	return n
}
