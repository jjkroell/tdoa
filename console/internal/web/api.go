package web

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"tdoaweb/internal/auth"
	"tdoaweb/internal/broker"
	"tdoaweb/internal/engine"
	"tdoaweb/internal/ingest"
	"tdoaweb/internal/meshcore"
	"tdoaweb/internal/store"
)

func wantSim(r *http.Request) bool { return r.URL.Query().Get("sim") == "1" }

func (s *Server) audit(r *http.Request, action, detail string) {
	s.st.Audit(userOf(r).Username, s.clientIP(r), action, detail)
}

func ctx(r *http.Request) (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.Context(), 20*time.Second)
}

// ---------- summary ----------

func (s *Server) handleSummary(w http.ResponseWriter, r *http.Request) {
	c, cancel := ctx(r)
	defer cancel()
	sm, err := s.st.Summary(c, wantSim(r))
	if err != nil {
		serverErr(w, err)
		return
	}
	run, _, _ := s.sim.Running()
	writeJSON(w, map[string]any{"summary": sm, "simRunning": run, "simData": s.st.HasSim(), "mqtt": s.mqtt.Connected.Load(),
		"now": time.Now().Unix()})
}

// ---------- receivers ----------

type rxOut struct {
	store.Receiver
	Arrivals24h int            `json:"arrivals24h"`
	Multi24h    int            `json:"multi24h"`
	Health      map[string]any `json:"health"`
}

// health picks the status fields worth showing; the rest stays server-side.
func health(js string) map[string]any {
	var m map[string]any
	if json.Unmarshal([]byte(js), &m) != nil {
		return nil
	}
	out := map[string]any{}
	for _, k := range []string{"up", "hdop", "pulses", "badpps", "badsec", "rx", "crc", "noedge", "nohdr", "untimed", "dropped",
		"restarts", "tc", "hfxo", "hfxofix", "nmeabad", "radio", "ppspin", "unsent", "fix",
		"gpsbytes", "nmea", "reset", "boots", "batt"} {
		if v, ok := m[k]; ok {
			out[k] = v
		}
	}
	return out
}

func (s *Server) handleReceivers(w http.ResponseWriter, r *http.Request) {
	c, cancel := ctx(r)
	defer cancel()
	rxs, err := s.st.Receivers()
	if err != nil {
		serverErr(w, err)
		return
	}
	act, _ := s.st.RxActivity(c)
	sim := wantSim(r)
	out := []rxOut{}
	for _, x := range rxs {
		if x.Sim != sim || x.Removed {
			continue
		}
		a := act[x.ID]
		out = append(out, rxOut{Receiver: x, Arrivals24h: a[0], Multi24h: a[1], Health: health(x.Status)})
	}
	writeJSON(w, out)
}

func (s *Server) handleReceiver(w http.ResponseWriter, r *http.Request) {
	x, err := s.st.Receiver(r.PathValue("id"))
	if err != nil {
		jsonErr(w, http.StatusNotFound, "no such receiver")
		return
	}
	writeJSON(w, rxOut{Receiver: x, Health: health(x.Status)})
}

// handleReceiverHistory returns a receiver's clock and temperature history,
// at most ~600 points whatever the span.
func (s *Server) handleReceiverHistory(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.st.Receiver(id); err != nil {
		jsonErr(w, http.StatusNotFound, "no such receiver")
		return
	}
	hours, _ := strconv.Atoi(r.URL.Query().Get("hours"))
	hours = max(1, min(720, hours))
	bucket := max(30, int64(hours)*3600/600)
	c, cancel := ctx(r)
	defer cancel()
	pts, err := s.st.RxHistory(c, id, time.Now().Unix()-int64(hours)*3600, bucket)
	if err != nil {
		serverErr(w, err)
		return
	}
	writeJSON(w, map[string]any{"bucket": bucket, "hours": hours, "points": pts})
}

func validLatLon(lat, lon *float64) bool {
	return lat != nil && lon != nil && !math.IsNaN(*lat) && !math.IsNaN(*lon) && math.Abs(*lat) <= 90 && math.Abs(*lon) <= 180
}

func (s *Server) handleReceiverEdit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var e store.ReceiverEdit
	if err := readJSON(r, &e); err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if e.Name != nil {
		n := strings.TrimSpace(*e.Name)
		if len(n) > 48 {
			jsonErr(w, http.StatusBadRequest, "name too long")
			return
		}
		e.Name = &n
	}
	if e.OffsetNs != nil && (math.IsNaN(*e.OffsetNs) || math.Abs(*e.OffsetNs) > 1e6) {
		jsonErr(w, http.StatusBadRequest, "offset must be within ±1 ms")
		return
	}
	if (e.Lat != nil || e.Lon != nil) && !validLatLon(e.Lat, e.Lon) {
		jsonErr(w, http.StatusBadRequest, "bad position")
		return
	}
	if err := s.st.EditReceiver(id, e); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			jsonErr(w, http.StatusNotFound, "no such receiver")
			return
		}
		serverErr(w, err)
		return
	}
	b, _ := json.Marshal(e)
	s.audit(r, "receiver.edit", id+" "+string(b))
	s.eng.InvalidateAll()
	writeJSON(w, map[string]bool{"ok": true})
}

// ---------- receiver broker logins ----------
//
// Receivers publish to the console's own broker with a login issued here. A
// receiver with no login cannot connect, so adding one is what lets it in.
// The password is shown once, in the reply, and only its SHA-256 is kept.

func (s *Server) issueLogin(id string) (string, error) {
	pw := auth.RandomPassword() + auth.RandomPassword() // ~2x the entropy of a user's first password
	ok, err := s.st.SetReceiverLogin(id, broker.Hash(pw))
	if err != nil {
		return "", err
	}
	if !ok {
		return "", sql.ErrNoRows
	}
	return pw, nil
}

func (s *Server) loginReply(w http.ResponseWriter, id, pw string) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, map[string]any{"id": id, "password": pw, "brokerUrl": s.cfg.BrokerURL, "prefix": "tdoa"})
}

func (s *Server) handleReceiverCreate(w http.ResponseWriter, r *http.Request) {
	if s.cfg.BrokerURL == "" {
		jsonErr(w, http.StatusConflict, "the console's broker is not set up")
		return
	}
	var b struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := readJSON(r, &b); err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	b.ID, b.Name = strings.TrimSpace(b.ID), strings.TrimSpace(b.Name)
	if b.ID == "" {
		b.ID = "rx-" + strings.ToUpper(hex.EncodeToString(randBytes(3)))
	}
	if !broker.IDRe.MatchString(b.ID) || strings.HasPrefix(b.ID, "sim-") {
		jsonErr(w, http.StatusBadRequest, "id: 1-32 letters, digits, . _ -; not sim-")
		return
	}
	if len(b.Name) > 48 {
		jsonErr(w, http.StatusBadRequest, "name too long")
		return
	}
	if old, err := s.st.Receiver(b.ID); err == nil && !old.Removed {
		jsonErr(w, http.StatusConflict, "that receiver already exists; issue it a new login instead")
		return
	} else if err == nil {
		// Removed earlier with its data kept: bring it back.
		if _, err := s.st.RestoreReceiver(b.ID, b.Name); err != nil {
			serverErr(w, err)
			return
		}
	} else if err := s.st.CreateReceiver(b.ID, b.Name); err != nil {
		serverErr(w, err)
		return
	}
	pw, err := s.issueLogin(b.ID)
	if err != nil {
		serverErr(w, err)
		return
	}
	s.audit(r, "receiver.create", b.ID)
	s.loginReply(w, b.ID, pw)
}

func (s *Server) handleReceiverLogin(w http.ResponseWriter, r *http.Request) {
	if s.cfg.BrokerURL == "" {
		jsonErr(w, http.StatusConflict, "the console's broker is not set up")
		return
	}
	id := r.PathValue("id")
	if !broker.IDRe.MatchString(id) || strings.HasPrefix(id, "sim-") {
		jsonErr(w, http.StatusBadRequest, "not a live receiver id")
		return
	}
	pw, err := s.issueLogin(id)
	if errors.Is(err, sql.ErrNoRows) {
		jsonErr(w, http.StatusNotFound, "no such live receiver")
		return
	} else if err != nil {
		serverErr(w, err)
		return
	}
	s.audit(r, "receiver.login", id+" new password")
	s.loginReply(w, id, pw)
}

func (s *Server) handleReceiverRevoke(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ok, err := s.st.SetReceiverLogin(id, nil)
	if err != nil {
		serverErr(w, err)
		return
	}
	if !ok {
		jsonErr(w, http.StatusNotFound, "no such live receiver")
		return
	}
	s.audit(r, "receiver.login", id+" revoked")
	writeJSON(w, map[string]bool{"ok": true})
}

// handleReceiverRemove takes a live receiver out. ?data=delete also deletes
// everything it recorded; otherwise its past arrivals keep counting.
func (s *Server) handleReceiverRemove(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	purge := r.URL.Query().Get("data") == "delete"
	res, err := s.st.RemoveReceiver(id, purge)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			jsonErr(w, http.StatusNotFound, "no such live receiver")
			return
		}
		serverErr(w, err)
		return
	}
	if purge {
		s.audit(r, "receiver.remove", fmt.Sprintf("%s with its data (%d arrivals, %d transmissions deleted)", id, res.Arrivals, res.Events))
	} else {
		s.audit(r, "receiver.remove", id+" (data kept)")
	}
	s.eng.InvalidateAll()
	writeJSON(w, map[string]any{"ok": true, "purged": purge, "removal": res})
}

func randBytes(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return b
}

// ---------- nodes ----------

var keyRe = regexp.MustCompile(`^(pk:[0-9A-F]{64}|pfx:[0-9A-F]{2,6})$`)

func nodeKey(r *http.Request) (string, bool) {
	k := r.PathValue("key")
	return k, keyRe.MatchString(k)
}

func (s *Server) handleNodes(w http.ResponseWriter, r *http.Request) {
	c, cancel := ctx(r)
	defer cancel()
	ns, err := s.st.Nodes(c, wantSim(r))
	if err != nil {
		serverErr(w, err)
		return
	}
	if ns == nil {
		ns = []store.Node{}
	}
	writeJSON(w, ns)
}

func (s *Server) handleNode(w http.ResponseWriter, r *http.Request) {
	k, ok := nodeKey(r)
	if !ok {
		jsonErr(w, http.StatusBadRequest, "bad key")
		return
	}
	c, cancel := ctx(r)
	defer cancel()
	n, err := s.st.Node(c, k)
	if err != nil {
		jsonErr(w, http.StatusNotFound, "no such node")
		return
	}
	evs, _ := s.st.Events(c, k, 1, 60, n.Sim)
	var truth any
	if n.Sim {
		for _, t := range s.sim.Truth() {
			if t.Key == k {
				truth = map[string]float64{"lat": t.Lat, "lon": t.Lon}
			}
		}
	}
	// Other advertised nodes sharing this prefix: a reminder that a short
	// prefix may be more than one radio.
	var also []map[string]string
	if strings.HasPrefix(k, "pfx:") {
		rows, err := s.st.DB.QueryContext(c, `SELECT pubkey, name FROM directory WHERE pubkey >= ? AND pubkey < ? LIMIT 8`, n.Prefix, n.Prefix+"G")
		if err == nil {
			for rows.Next() {
				var pk, name string
				rows.Scan(&pk, &name)
				also = append(also, map[string]string{"pubkey": pk, "name": name})
			}
			rows.Close()
		}
	}
	writeJSON(w, map[string]any{"node": n, "events": evs, "truth": truth, "prefixMatches": also})
}

func (s *Server) handleReference(w http.ResponseWriter, r *http.Request) {
	k, ok := nodeKey(r)
	if !ok {
		jsonErr(w, http.StatusBadRequest, "bad key")
		return
	}
	var body struct {
		On   bool     `json:"on"`
		Lat  *float64 `json:"lat"`
		Lon  *float64 `json:"lon"`
		Note string   `json:"note"`
	}
	if err := readJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.On && !validLatLon(body.Lat, body.Lon) {
		jsonErr(w, http.StatusBadRequest, "a reference needs a valid position")
		return
	}
	if !body.On {
		body.Lat, body.Lon = nil, nil
	}
	if len(body.Note) > 200 {
		body.Note = body.Note[:200]
	}
	if err := s.st.SetReference(k, body.On, body.Lat, body.Lon, body.Note); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			jsonErr(w, http.StatusNotFound, "no such node")
			return
		}
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.audit(r, "node.reference", fmt.Sprintf("%s on=%v", k, body.On))
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) handleRecompute(w http.ResponseWriter, r *http.Request) {
	k, ok := nodeKey(r)
	if !ok {
		jsonErr(w, http.StatusBadRequest, "bad key")
		return
	}
	c, cancel := ctx(r)
	defer cancel()
	if err := s.eng.EstimateNode(c, k); err != nil {
		jsonErr(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func writePNG(w http.ResponseWriter, b []byte, bounds [4]float64) {
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Bounds", fmt.Sprintf("%.6f,%.6f,%.6f,%.6f", bounds[0], bounds[1], bounds[2], bounds[3]))
	w.Write(b)
}

func (s *Server) handleNodeHeat(w http.ResponseWriter, r *http.Request) {
	k, ok := nodeKey(r)
	if !ok {
		jsonErr(w, http.StatusBadRequest, "bad key")
		return
	}
	c, cancel := ctx(r)
	defer cancel()
	b, bounds, err := s.eng.NodeHeat(c, k)
	if err != nil {
		jsonErr(w, http.StatusNotFound, "no surface for this node yet")
		return
	}
	writePNG(w, b, bounds)
}

func (s *Server) handleGlobalHeat(w http.ResponseWriter, r *http.Request) {
	c, cancel := ctx(r)
	defer cancel()
	b, bounds, err := s.eng.GlobalHeat(c, wantSim(r), r.URL.Query().Get("rough") == "1")
	if err != nil {
		jsonErr(w, http.StatusNotFound, err.Error())
		return
	}
	writePNG(w, b, bounds)
}

// ---------- events ----------

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	minRx, _ := strconv.Atoi(q.Get("min"))
	limit, _ := strconv.Atoi(q.Get("limit"))
	if minRx < 1 {
		minRx = 1
	}
	if limit < 1 || limit > 500 {
		limit = 150
	}
	node := q.Get("node")
	if node != "" && !keyRe.MatchString(node) {
		jsonErr(w, http.StatusBadRequest, "bad node")
		return
	}
	c, cancel := ctx(r)
	defer cancel()
	evs, err := s.st.Events(c, node, minRx, limit, wantSim(r))
	if err != nil {
		serverErr(w, err)
		return
	}
	type outEv struct {
		store.EventRow
		Type string `json:"type"`
	}
	out := make([]outEv, 0, len(evs))
	for _, e := range evs {
		out = append(out, outEv{e, meshcore.PayloadName(e.PayloadType)})
	}
	writeJSON(w, out)
}

func (s *Server) handleGeometry(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	c, cancel := ctx(r)
	defer cancel()
	g, err := s.eng.EventGeometry(c, id)
	if err != nil {
		jsonErr(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, g)
}

// ---------- calibration ----------

func (s *Server) handleCalibration(w http.ResponseWriter, r *http.Request) {
	c, cancel := ctx(r)
	defer cancel()
	sim := wantSim(r)
	res, err := s.eng.Calibrate(c, sim)
	if err != nil {
		jsonErr(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, map[string]any{"result": res, "auto": s.eng.AutoOn(), "last": s.eng.LastAuto(sim),
		"everyMin": int(engine.AutoEvery.Minutes())})
}

// handleCalibrationAuto pauses or resumes automatic calibration, or runs
// it now.
func (s *Server) handleCalibrationAuto(w http.ResponseWriter, r *http.Request) {
	var body struct {
		On  *bool `json:"on"`
		Run bool  `json:"run"`
	}
	if err := readJSON(r, &body); err != nil || (body.On == nil && !body.Run) {
		jsonErr(w, http.StatusBadRequest, "send on or run")
		return
	}
	if body.On != nil {
		v := "0"
		if *body.On {
			v = "1"
		}
		s.st.SetSetting("cal.auto", v)
		s.audit(r, "calibration.auto."+map[bool]string{true: "on", false: "off"}[*body.On], "")
	}
	var st *engine.AutoStatus
	if body.Run {
		c, cancel := ctx(r)
		defer cancel()
		var err error
		if st, err = s.eng.AutoCalibrate(c, wantSim(r), true); err != nil {
			serverErr(w, err)
			return
		}
		s.audit(r, "calibration.run", "")
	}
	writeJSON(w, map[string]any{"auto": s.eng.AutoOn(), "last": st})
}

func (s *Server) handleCalibrationApply(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Offsets map[string]float64 `json:"offsets"`
	}
	if err := readJSON(r, &body); err != nil || len(body.Offsets) == 0 || len(body.Offsets) > 200 {
		jsonErr(w, http.StatusBadRequest, "send offsets")
		return
	}
	for id, v := range body.Offsets {
		if !ingest.ValidID(id) || math.IsNaN(v) || math.Abs(v) > 1e6 {
			jsonErr(w, http.StatusBadRequest, "bad offset for "+id)
			return
		}
	}
	for id, v := range body.Offsets {
		v := math.Round(v)
		if err := s.st.EditReceiver(id, store.ReceiverEdit{OffsetNs: &v}); err != nil && !errors.Is(err, sql.ErrNoRows) {
			serverErr(w, err)
			return
		}
	}
	b, _ := json.Marshal(body.Offsets)
	s.audit(r, "calibration.apply", string(b))
	s.eng.InvalidateAll()
	writeJSON(w, map[string]bool{"ok": true})
}

// ---------- settings ----------

type settingDef struct {
	Key      string   `json:"key"`
	Label    string   `json:"label"`
	Help     string   `json:"help"`
	Def      string   `json:"default"`
	Min, Max float64  `json:"-"`
	Choices  []string `json:"choices,omitempty"`
}

var settingDefs = []settingDef{
	{Key: "solver.sigma_ns", Label: "Timing error per receiver (ns)", Help: "1-sigma core of the error model. Lower = tighter, more confident surfaces.", Def: "2000", Min: 50, Max: 50000},
	{Key: "solver.nu", Label: "Outlier tolerance (ν)", Help: "Student-t degrees of freedom. 2–5 shrugs off the ~30 µs second lump; 30+ behaves like least squares.", Def: "4", Min: 1, Max: 100},
	{Key: "solver.window_days", Label: "Events window (days)", Help: "How far back a node's estimate looks.", Def: "14", Min: 1, Max: 365},
	{Key: "cal.min_samples", Label: "Calibration: reference arrivals needed", Help: "A receiver's offset is only set automatically once it has heard this many reference transmissions.", Def: "50", Min: 5, Max: 100000},
	{Key: "cal.max_spread_ns", Label: "Calibration: largest spread allowed (ns)", Help: "Automatic calibration leaves a receiver alone if its reference timings scatter more than this (median).", Def: "3000", Min: 100, Max: 50000},
	{Key: "cal.uncal_ns", Label: "Uncalibrated receiver delay (ns)", Help: "How big an unknown fixed delay to allow for a receiver that is not calibrated yet. Widens the heat around nodes it hears.", Def: "1500", Min: 0, Max: 20000},
	{Key: "solver.pad_km", Label: "Search margin (km)", Help: "How far beyond the outermost receivers the search reaches.", Def: "40", Min: 5, Max: 300},
	{Key: "stamp", Label: "Timestamp used", Help: "End-of-packet (RxDone) or header-valid. Applies to packets arriving from now on.", Def: "end", Choices: []string{"end", "header"}},
	{Key: "retention.single_days", Label: "Keep single-receiver events (days)", Help: "They carry no position information; kept for activity counts.", Def: "14", Min: 1, Max: 365},
	{Key: "retention.all_days", Label: "Keep all events (days)", Help: "Older events and their raw bytes are deleted.", Def: "120", Min: 7, Max: 3650},
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	vals := map[string]string{}
	for _, d := range settingDefs {
		vals[d.Key] = s.st.Setting(d.Key, d.Def)
	}
	writeJSON(w, map[string]any{"defs": settingDefs, "values": vals})
}

func (s *Server) handleSettingsSave(w http.ResponseWriter, r *http.Request) {
	var body map[string]string
	if err := readJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	for k, v := range body {
		var def *settingDef
		for i := range settingDefs {
			if settingDefs[i].Key == k {
				def = &settingDefs[i]
			}
		}
		if def == nil {
			jsonErr(w, http.StatusBadRequest, "unknown setting "+k)
			return
		}
		if len(def.Choices) > 0 {
			ok := false
			for _, c := range def.Choices {
				ok = ok || c == v
			}
			if !ok {
				jsonErr(w, http.StatusBadRequest, def.Label+": pick one of "+strings.Join(def.Choices, ", "))
				return
			}
		} else if f, err := strconv.ParseFloat(v, 64); err != nil || f < def.Min || f > def.Max {
			jsonErr(w, http.StatusBadRequest, fmt.Sprintf("%s: %g to %g", def.Label, def.Min, def.Max))
			return
		}
	}
	for k, v := range body {
		s.st.SetSetting(k, v)
	}
	b, _ := json.Marshal(body)
	s.audit(r, "settings", string(b))
	s.eng.InvalidateAll()
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) handleSystem(w http.ResponseWriter, r *http.Request) {
	in := s.in
	in.Stats.Lock()
	stats := map[string]any{"lines": in.Stats.Lines, "packets": in.Stats.Packets, "status": in.Stats.Status, "rejected": in.Stats.Rejected,
		"events": in.Stats.Events, "late": in.Stats.Late, "lastReject": in.Stats.LastReject}
	in.Stats.Unlock()
	lastErr, _ := s.mqtt.LastErr.Load().(string)
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	var dbBytes int64
	s.st.DB.QueryRow(`SELECT page_count*page_size FROM pragma_page_count(), pragma_page_size()`).Scan(&dbBytes)
	writeJSON(w, map[string]any{
		"ingest": stats, "pending": in.Pending(),
		"mqtt":   map[string]any{"connected": s.mqtt.Connected.Load(), "since": s.mqtt.Since.Load(), "lastMsg": s.mqtt.LastMsg.Load(), "lastErr": lastErr},
		"uptime": int64(time.Since(s.start).Seconds()), "heapMB": ms.HeapAlloc >> 20, "dbBytes": dbBytes, "version": s.cfg.Version,
		"streams": s.hub.Count(),
	})
}

// ---------- users ----------

var nameRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{2,32}$`)

func (s *Server) handleUsers(w http.ResponseWriter, r *http.Request) {
	us, err := s.st.Users()
	if err != nil {
		serverErr(w, err)
		return
	}
	writeJSON(w, us)
}

// handleUserCreate makes an account with a one-time password shown once to
// the admin who made it; the new user must change it and enrol TOTP.
func (s *Server) handleUserCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Username string `json:"username"`
		Role     string `json:"role"`
	}
	if err := readJSON(r, &body); err != nil || !nameRe.MatchString(body.Username) || (body.Role != "admin" && body.Role != "viewer") {
		jsonErr(w, http.StatusBadRequest, "username: 2-32 letters, digits, . _ -; role: admin or viewer")
		return
	}
	pw := auth.RandomPassword()
	h, err := auth.HashPassword(pw)
	if err != nil {
		serverErr(w, err)
		return
	}
	if _, err := s.st.CreateUser(body.Username, h, body.Role, true); err != nil {
		jsonErr(w, http.StatusConflict, "that username is taken")
		return
	}
	s.audit(r, "user.create", body.Username+" "+body.Role)
	writeJSON(w, map[string]string{"password": pw})
}

func (s *Server) handleUserAction(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "bad id")
		return
	}
	u, err := s.st.UserByID(id)
	if err != nil {
		jsonErr(w, http.StatusNotFound, "no such user")
		return
	}
	me := userOf(r)
	act := r.PathValue("action")
	self := me.ID == u.ID
	lastAdmin := u.Role == "admin" && !u.Disabled && s.st.CountAdmins() <= 1
	var out any = map[string]bool{"ok": true}
	switch act {
	case "disable", "delete", "demote":
		if self || lastAdmin {
			jsonErr(w, http.StatusConflict, "you cannot do that to yourself or the last admin")
			return
		}
		switch act {
		case "disable":
			err = s.st.SetUserDisabled(id, true)
		case "delete":
			err = s.st.DeleteUser(id)
		case "demote":
			err = s.st.SetUserRole(id, "viewer")
			s.st.DeleteSessions(id)
		}
	case "enable":
		err = s.st.SetUserDisabled(id, false)
	case "promote":
		err = s.st.SetUserRole(id, "admin")
	case "unlock":
		err = s.st.Unlock(id)
	case "reset-totp":
		if self {
			jsonErr(w, http.StatusConflict, "ask another admin, or use the command line")
			return
		}
		err = s.st.ResetTOTP(id)
		s.st.DeleteSessions(id)
	case "reset-password":
		if self {
			jsonErr(w, http.StatusConflict, "use Account → change password")
			return
		}
		pw := auth.RandomPassword()
		h, herr := auth.HashPassword(pw)
		if herr != nil {
			serverErr(w, herr)
			return
		}
		err = s.st.SetPassword(id, h, true)
		s.st.DeleteSessions(id)
		out = map[string]string{"password": pw}
	case "signout":
		s.st.DeleteSessions(id)
	default:
		jsonErr(w, http.StatusNotFound, "unknown action")
		return
	}
	if err != nil {
		serverErr(w, err)
		return
	}
	s.audit(r, "user."+act, u.Username)
	writeJSON(w, out)
}

func (s *Server) handleAudit(w http.ResponseWriter, r *http.Request) {
	a, err := s.st.AuditLog(300)
	if err != nil {
		serverErr(w, err)
		return
	}
	writeJSON(w, a)
}

func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	ss, err := s.st.Sessions()
	if err != nil {
		serverErr(w, err)
		return
	}
	writeJSON(w, ss)
}

// ---------- simulator ----------

func (s *Server) handleSim(w http.ResponseWriter, r *http.Request) {
	run, since, sent := s.sim.Running()
	out := map[string]any{"running": run, "since": since.Unix(), "sent": sent, "hasData": s.st.HasSim()}
	if r.URL.Query().Get("truth") == "1" {
		out["truth"] = s.sim.Truth()
	}
	writeJSON(w, out)
}

func (s *Server) handleSimAction(w http.ResponseWriter, r *http.Request) {
	switch r.PathValue("action") {
	case "start":
		s.sim.Start(16)
	case "stop":
		s.sim.Stop()
	case "purge", "restart":
		// restart = purge, then start with newly invented nodes: the picture builds from nothing
		s.sim.Stop()
		s.in.DropSim()
		if err := s.st.PurgeSim(); err != nil {
			serverErr(w, err)
			return
		}
		s.sim.Forget()
		s.eng.InvalidateAll()
		if r.PathValue("action") == "restart" {
			s.sim.Start(16)
		}
	default:
		jsonErr(w, http.StatusNotFound, "unknown action")
		return
	}
	s.audit(r, "sim."+r.PathValue("action"), "")
	writeJSON(w, map[string]bool{"ok": true})
}
