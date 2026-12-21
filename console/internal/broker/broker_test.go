package broker

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"tdoaweb/internal/store"
)

func setup(t *testing.T) (*Auth, *store.Store) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.CreateReceiver("rx-AAA111", ""); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.SetReceiverLogin("rx-AAA111", Hash("right-password-for-a")); !ok || err != nil {
		t.Fatal(ok, err)
	}
	st.CreateReceiver("rx-BBB222", "") // exists, but has no login
	return &Auth{St: st, Prefix: "tdoa", CollectorUser: "tdoa-collector", CollectorPass: func() string { return "collector-secret" }}, st
}

func call(t *testing.T, h http.Handler, path string, q request) bool {
	b, _ := json.Marshal(q)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", path, bytes.NewReader(b)))
	var r reply
	if err := json.Unmarshal(w.Body.Bytes(), &r); err != nil {
		t.Fatalf("%s: %v %q", path, err, w.Body.String())
	}
	return r.Ok
}

func TestLogins(t *testing.T) {
	a, _ := setup(t)
	h := a.Handler()
	for _, c := range []struct {
		user, pass string
		want       bool
	}{
		{"rx-AAA111", "right-password-for-a", true},
		{"rx-AAA111", "wrong", false},
		{"rx-BBB222", "anything", false},  // known receiver, no login issued
		{"rx-CCC333", "anything", false},  // unknown receiver
		{"sim-benson", "anything", false}, // simulator ids never log in
		{"tdoa-collector", "collector-secret", true},
		{"tdoa-collector", "nope", false},
		{"", "x", false},
	} {
		if got := call(t, h, "/user", request{Username: c.user, Password: c.pass}); got != c.want {
			t.Errorf("login %s/%s = %v, want %v", c.user, c.pass, got, c.want)
		}
	}
	if call(t, h, "/superuser", request{Username: "tdoa-collector"}) {
		t.Error("superuser must always be refused")
	}
}

func TestTopics(t *testing.T) {
	a, st := setup(t)
	for _, c := range []struct {
		user, topic string
		acc         int
		want        bool
	}{
		{"rx-AAA111", "tdoa/rx-AAA111/packets", accWrite, true},
		{"rx-AAA111", "tdoa/rx-AAA111/status", accWrite, true},
		{"rx-AAA111", "tdoa/rx-AAA111/other", accWrite, false},
		{"rx-AAA111", "tdoa/rx-BBB222/packets", accWrite, false}, // posing as another receiver
		{"rx-AAA111", "meshcore/X/Y/packets", accWrite, false},
		{"rx-AAA111", "tdoa/rx-AAA111/packets", accRead, false}, // receivers never read
		{"rx-AAA111", "tdoa/#", accSubscribe, false},
		{"rx-AAA111", "tdoa/rx-AAA111/+", accWrite, false},
		{"rx-BBB222", "tdoa/rx-BBB222/packets", accWrite, false}, // no login
		{"tdoa-collector", "tdoa/+/packets", accSubscribe, true},
		{"tdoa-collector", "tdoa/rx-AAA111/packets", accRead, true},
		{"tdoa-collector", "#", accSubscribe, false},
		{"tdoa-collector", "+/+/packets", accSubscribe, false},
		{"tdoa-collector", "meshcore/#", accSubscribe, false},
		{"tdoa-collector", "tdoa/rx-AAA111/packets", accWrite, false}, // never writes
		{"tdoa-collector", "$SYS/broker/uptime", accSubscribe, false},
		{"stranger", "tdoa/stranger/packets", accWrite, false},
	} {
		if got, why := a.Allowed(c.user, c.topic, c.acc); got != c.want {
			t.Errorf("%s %s acc=%d = %v (%s), want %v", c.user, c.topic, c.acc, got, why, c.want)
		}
	}
	// Revoking stops publishing at the next check.
	st.SetReceiverLogin("rx-AAA111", nil)
	if ok, _ := a.Allowed("rx-AAA111", "tdoa/rx-AAA111/packets", accWrite); ok {
		t.Error("a revoked receiver may still publish")
	}
	if call(t, a.Handler(), "/user", request{Username: "rx-AAA111", Password: "right-password-for-a"}) {
		t.Error("a revoked receiver may still log in")
	}
}

func TestGuessingIsCapped(t *testing.T) {
	a, _ := setup(t)
	h := a.Handler()
	for i := 0; i < 25; i++ {
		call(t, h, "/user", request{Username: "rx-AAA111", Password: "guess"})
	}
	if call(t, h, "/user", request{Username: "rx-AAA111", Password: "right-password-for-a"}) {
		t.Error("after 20 failures in 10 minutes even the right password should wait")
	}
}
