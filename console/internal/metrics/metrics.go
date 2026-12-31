// Package metrics serves receiver and collector health in the Prometheus
// text format, for a Prometheus and Grafana on the same machine.
//
// It is served on its own loopback-only listener, never on the console's
// public one, and has no login: so it must never carry anything private.
// It gives health only: no node, no estimate, no receiver position or name,
// and no status field that could locate anything (lat, lon, alt, utc).
package metrics

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"tdoaweb/internal/broker"
	"tdoaweb/internal/engine"
	"tdoaweb/internal/ingest"
	"tdoaweb/internal/sim"
	"tdoaweb/internal/store"
)

type Source struct {
	St      *store.Store
	In      *ingest.Ingest
	Eng     *engine.Engine
	Sim     *sim.Sim
	MQTT    *ingest.MQTTState
	Broker  *broker.Auth // nil when the console's own broker is off
	Version string
	Started time.Time
}

// statusGauges and statusCounters are the receiver status fields exported,
// with their help text. Only these fields are read: a new firmware field is
// never exported by accident.
var statusGauges = []struct{ key, name, help string }{
	{"hdop", "tdoa_receiver_gps_hdop", "GPS horizontal dilution of precision (lower is better)."},
	{"up", "tdoa_receiver_uptime_seconds", "Seconds since the receiver started."},
	{"batt", "tdoa_receiver_battery_volts", "Battery voltage, on boards that can measure it."},
	{"unsent", "tdoa_receiver_unsent", "Lines the receiver could not send (its count since start)."},
}

var statusCounters = []struct{ key, name, help string }{
	{"pulses", "tdoa_receiver_pps_pulses_total", "PPS pulses seen since the receiver started."},
	{"badpps", "tdoa_receiver_pps_bad_total", "PPS pulses rejected as out of step since the receiver started."},
	{"badsec", "tdoa_receiver_bad_seconds_total", "Seconds the receiver could not label since it started."},
	{"rx", "tdoa_receiver_rx_total", "Packets received by the radio since the receiver started."},
	{"crc", "tdoa_receiver_crc_errors_total", "Packets with CRC errors since the receiver started."},
	{"noedge", "tdoa_receiver_no_edge_total", "Packets with no timing edge since the receiver started."},
	{"nohdr", "tdoa_receiver_no_header_total", "Packets with no header stamp since the receiver started."},
	{"untimed", "tdoa_receiver_untimed_total", "Packets received while not locked since the receiver started."},
	{"dropped", "tdoa_receiver_dropped_total", "Packets dropped by the receiver since it started."},
	{"restarts", "tdoa_receiver_radio_restarts_total", "Radio restarts since the receiver started."},
	{"sent", "tdoa_receiver_sent_total", "Lines sent by the receiver since it started."},
	{"boots", "tdoa_receiver_boots_total", "Times the receiver has started since its settings were last erased."},
	{"gpsbytes", "tdoa_receiver_gps_bytes_total", "Bytes received from the GPS module since the receiver started."},
	{"nmeabad", "tdoa_receiver_nmea_bad_total", "Bad GPS sentences since the receiver started."},
	{"hfxofix", "tdoa_receiver_hfxo_fixes_total", "Times the receiver had to restart its crystal since it started."},
}

func (m *Source) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if r.URL.Path != "/metrics" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	b := bufio.NewWriter(w)
	defer b.Flush()
	m.write(b)
}

type out struct {
	w    *bufio.Writer
	seen map[string]bool
}

func (o *out) head(name, typ, help string) {
	if o.seen[name] {
		return
	}
	o.seen[name] = true
	fmt.Fprintf(o.w, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, typ)
}

func (o *out) put(name, typ, help, labels string, v float64) {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return
	}
	o.head(name, typ, help)
	if labels != "" {
		labels = "{" + labels + "}"
	}
	fmt.Fprintf(o.w, "%s%s %s\n", name, labels, strconv.FormatFloat(v, 'g', -1, 64))
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// label quotes a label value. Receiver ids are already restricted to
// [A-Za-z0-9._-], but quote properly anyway.
func label(k, v string) string {
	v = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(v)
	return k + `="` + v + `"`
}

func (m *Source) write(w *bufio.Writer) {
	o := &out{w: w, seen: map[string]bool{}}
	now := time.Now()

	o.put("tdoa_build_info", "gauge", "Console version.", label("version", m.Version), 1)
	o.put("tdoa_start_time_seconds", "gauge", "When the console started (Unix time).", "", float64(m.Started.Unix()))

	// Receivers.
	rxs, err := m.St.Receivers()
	o.put("tdoa_metrics_db_ok", "gauge", "1 when the receiver list could be read for this scrape.", "", b2f(err == nil))
	m.In.Stats.Lock()
	pk := make(map[string]int64, len(m.In.Stats.RxPackets))
	for k, v := range m.In.Stats.RxPackets {
		pk[k] = v
	}
	st := struct{ Lines, Packets, Status, Rejected, Events, Late int64 }{m.In.Stats.Lines, m.In.Stats.Packets,
		m.In.Stats.Status, m.In.Stats.Rejected, m.In.Stats.Events, m.In.Stats.Late}
	m.In.Stats.Unlock()

	for _, rx := range rxs {
		if rx.Removed {
			continue
		}
		l := label("receiver", rx.ID) + "," + label("sim", strconv.FormatBool(rx.Sim))
		o.put("tdoa_receiver_enabled", "gauge", "1 when the receiver is enabled.", l, b2f(rx.Enabled))
		o.put("tdoa_receiver_gps_locked", "gauge", "1 when the receiver's clock is locked to GPS (last status).", l, b2f(rx.Locked))
		o.put("tdoa_receiver_gps_sats", "gauge", "GPS satellites in use (last status).", l, float64(rx.Sats))
		if rx.ClockPPM != nil {
			o.put("tdoa_receiver_clock_ppm", "gauge", "Receiver crystal error in parts per million, measured against GPS.", l, *rx.ClockPPM)
		}
		if rx.LastStatus > 0 {
			o.put("tdoa_receiver_last_status_time_seconds", "gauge", "When the last status report arrived (Unix time).", l, float64(rx.LastStatus))
			o.put("tdoa_receiver_status_age_seconds", "gauge", "Seconds since the last status report.", l, now.Sub(time.Unix(rx.LastStatus, 0)).Seconds())
		}
		if rx.LastSeen > 0 {
			o.put("tdoa_receiver_last_seen_time_seconds", "gauge", "When the receiver was last heard from (Unix time).", l, float64(rx.LastSeen))
		}
		o.put("tdoa_receiver_offset_ns", "gauge", "Calibrated timing offset applied to the receiver, in nanoseconds.", l, rx.OffsetNs)
		if rx.CalAt > 0 {
			o.put("tdoa_receiver_calibration_spread_ns", "gauge", "Spread (MAD) of the reference arrivals behind the last calibration, in nanoseconds.", l, rx.CalMAD)
			o.put("tdoa_receiver_calibration_arrivals", "gauge", "Reference arrivals behind the last calibration.", l, float64(rx.CalN))
		}
		o.put("tdoa_receiver_packets_total", "counter", "Packet lines accepted from the receiver since the console started.", l, float64(pk[rx.ID]))
		statusFields(o, l, rx.Status)
	}

	// Collector.
	o.put("tdoa_ingest_lines_total", "counter", "Lines handled (live and simulated) since the console started.", "", float64(st.Lines))
	o.put("tdoa_ingest_packets_total", "counter", "Packet lines accepted (live and simulated).", "", float64(st.Packets))
	o.put("tdoa_ingest_status_total", "counter", "Status lines accepted (live and simulated).", "", float64(st.Status))
	o.put("tdoa_ingest_rejected_total", "counter", "Lines refused (bad format, wrong id, out of range).", "", float64(st.Rejected))
	o.put("tdoa_ingest_events_total", "counter", "Transmissions saved (live and simulated).", "", float64(st.Events))
	o.put("tdoa_ingest_late_total", "counter", "Arrivals that came after their transmission was saved.", "", float64(st.Late))
	o.put("tdoa_ingest_pending", "gauge", "Transmissions waiting to be saved.", "", float64(m.In.Pending()))

	// MQTT link from the collector to the broker.
	if m.MQTT != nil {
		o.put("tdoa_mqtt_connected", "gauge", "1 when the collector is connected to the broker.", "", b2f(m.MQTT.Connected.Load()))
		if t := m.MQTT.LastMsg.Load(); t > 0 {
			o.put("tdoa_mqtt_last_message_time_seconds", "gauge", "When the collector last received a message (Unix time).", "", float64(t))
		}
	}
	if m.Broker != nil {
		o.put("tdoa_broker_logins_total", "counter", "Broker logins accepted.", `result="ok"`, float64(m.Broker.LoginsOK.Load()))
		o.put("tdoa_broker_logins_total", "counter", "Broker logins accepted.", `result="refused"`, float64(m.Broker.LoginsRefused.Load()))
		o.put("tdoa_broker_topics_denied_total", "counter", "Broker topic requests denied.", "", float64(m.Broker.TopicsDenied.Load()))
	}

	// Solver.
	o.put("tdoa_engine_passes_total", "counter", "Solver passes run.", "", float64(m.Eng.Passes.Load()))
	o.put("tdoa_engine_estimates_total", "counter", "Node estimates made.", "", float64(m.Eng.Estimates.Load()))
	o.put("tdoa_engine_last_pass_seconds", "gauge", "How long the last solver pass took.", "", time.Duration(m.Eng.LastPassNs.Load()).Seconds())

	if m.Sim != nil {
		on, _, _ := m.Sim.Running()
		o.put("tdoa_sim_running", "gauge", "1 when the simulator is on.", "", b2f(on))
	}
}

// statusFields exports the listed numeric fields of a receiver's last status
// line and the chip temperature. Everything else in the line is ignored.
func statusFields(o *out, l, raw string) {
	if raw == "" {
		return
	}
	var f map[string]any
	if json.Unmarshal([]byte(raw), &f) != nil {
		return
	}
	num := func(k string) (float64, bool) {
		v, ok := f[k].(float64)
		return v, ok
	}
	if v, ok := num("tc"); ok && v > -60 && v < 130 {
		o.put("tdoa_receiver_chip_celsius", "gauge", "Receiver chip temperature in degrees Celsius.", l, v)
	}
	for _, g := range statusGauges {
		if v, ok := num(g.key); ok && v >= 0 {
			o.put(g.name, "gauge", g.help, l, v)
		}
	}
	for _, c := range statusCounters {
		if v, ok := num(c.key); ok && v >= 0 {
			o.put(c.name, "counter", c.help, l, v)
		}
	}
}
