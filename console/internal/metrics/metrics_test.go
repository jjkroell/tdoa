package metrics

import (
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"tdoaweb/internal/broker"
	"tdoaweb/internal/engine"
	"tdoaweb/internal/ingest"
	"tdoaweb/internal/store"
)

func TestMetricsHealthOnly(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	in := ingest.New(st)
	// A status line with a position, as a real receiver sends it.
	line := `{"t":"status","id":"rx-TEST01","fw":"0.1.1","hw":"Wio Tracker L1","hz":16000000,"locked":true,"fix":true,` +
		`"sats":17,"hdop":0.6,"lat":49.123456,"lon":-123.654321,"alt":42.5,"utc":1797909790,"pulses":100,"badpps":0,` +
		`"tc":21.5,"lastper":15999840}`
	if err := in.Handle("test", "rx-TEST01", []byte(line), false); err != nil {
		t.Fatal(err)
	}
	ba := &broker.Auth{St: st}
	ba.LoginsOK.Add(2)
	src := &Source{St: st, In: in, Eng: engine.New(st), MQTT: &ingest.MQTTState{}, Broker: ba, Version: "test", Started: time.Now()}

	rec := httptest.NewRecorder()
	src.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	body := rec.Body.String()
	if rec.Code != 200 {
		t.Fatalf("status %d", rec.Code)
	}
	for _, want := range []string{
		`tdoa_receiver_gps_locked{receiver="rx-TEST01",sim="false"} 1`,
		`tdoa_receiver_gps_sats{receiver="rx-TEST01",sim="false"} 17`,
		`tdoa_receiver_chip_celsius{receiver="rx-TEST01",sim="false"} 21.5`,
		`tdoa_receiver_clock_ppm{receiver="rx-TEST01",sim="false"} -10`,
		`tdoa_receiver_pps_pulses_total{receiver="rx-TEST01",sim="false"} 100`,
		`tdoa_broker_logins_total{result="ok"} 2`,
		"# TYPE tdoa_broker_logins_total counter",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Count(body, "# TYPE tdoa_broker_logins_total") != 1 {
		t.Error("TYPE line repeated")
	}
	// Nothing that could place the receiver.
	for _, bad := range []string{"49.12", "123.65", "42.5", "1797909790"} {
		if strings.Contains(body, bad) {
			t.Errorf("metrics leak %q:\n%s", bad, body)
		}
	}
	if m := regexp.MustCompile(`(?i)\b(lat|lon|alt|latitude|longitude|position|utc)\b`).FindString(body); m != "" {
		t.Errorf("metrics mention %q", m)
	}

	rec = httptest.NewRecorder()
	src.ServeHTTP(rec, httptest.NewRequest("POST", "/metrics", nil))
	if rec.Code != 405 {
		t.Errorf("POST gave %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	src.ServeHTTP(rec, httptest.NewRequest("GET", "/api/nodes", nil))
	if rec.Code != 404 {
		t.Errorf("other path gave %d", rec.Code)
	}
}
