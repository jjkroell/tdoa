// Package broker answers the console's own MQTT broker (Mosquitto with the
// mosquitto-go-auth HTTP backend) when it asks whether a login or a topic is
// allowed. It is served on its own loopback-only listener, never on the
// public one: it would otherwise be an oracle for passwords.
//
// Accounts:
//   - the collector (tdoad itself): may subscribe/read under <prefix>/, never write;
//   - each live receiver with a login the console issued: may publish exactly
//     <prefix>/<id>/packets and <prefix>/<id>/status, never read;
//   - nobody else. A receiver the console does not know cannot connect at all.
//
// Receiver passwords are long random strings the console generates, so a
// SHA-256 of them is stored and compared (no slow hash is needed for secrets
// nobody chose). Revoking a login takes effect at the next check, which the
// broker caches for at most auth_opt_acl_cache_seconds.
package broker

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"log"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tdoaweb/internal/store"
)

// mosquitto-go-auth "acc" values.
const (
	accRead      = 1
	accWrite     = 2
	accSubscribe = 4
)

// IDRe is what a live receiver id may look like (it becomes a topic level).
var IDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,31}$`)

type Auth struct {
	St            *store.Store
	Prefix        string // topic prefix, normally "tdoa"
	CollectorUser string
	CollectorPass func() string // read when needed, so a changed file is picked up

	mu    sync.Mutex
	fails map[string][]time.Time // recent failed logins per username

	// Counters for metrics.
	LoginsOK, LoginsRefused, TopicsDenied atomic.Int64
}

// Hash is what is stored for a receiver password.
func Hash(pw string) []byte { h := sha256.Sum256([]byte(pw)); return h[:] }

type reply struct {
	Ok    bool   `json:"Ok"`
	Error string `json:"Error,omitempty"`
}

type request struct {
	Username string `json:"username"`
	Password string `json:"password"`
	ClientID string `json:"clientid"`
	Topic    string `json:"topic"`
	Acc      int    `json:"acc"`
}

// Handler serves /user, /superuser and /acl for the broker plugin.
func (a *Auth) Handler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("POST /user", a.user)
	m.HandleFunc("POST /superuser", func(w http.ResponseWriter, _ *http.Request) { write(w, false, "no superusers") })
	m.HandleFunc("POST /acl", a.acl)
	return m
}

func write(w http.ResponseWriter, ok bool, why string) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(reply{Ok: ok, Error: why})
}

func read(w http.ResponseWriter, r *http.Request) (request, bool) {
	var q request
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&q); err != nil {
		write(w, false, "bad request")
		return q, false
	}
	return q, true
}

// tooMany reports whether a username has failed 20 times in the last 10
// minutes; it is then refused without checking, which slows guessing and
// keeps a flood of bad logins cheap.
func (a *Auth) tooMany(user string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.fails == nil {
		a.fails = map[string][]time.Time{}
	}
	cut := time.Now().Add(-10 * time.Minute)
	f := a.fails[user]
	for len(f) > 0 && f[0].Before(cut) {
		f = f[1:]
	}
	a.fails[user] = f
	return len(f) >= 20
}

func (a *Auth) failed(user string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.fails == nil {
		a.fails = map[string][]time.Time{}
	}
	if len(a.fails) > 10000 { // never grow without bound
		a.fails = map[string][]time.Time{}
	}
	a.fails[user] = append(a.fails[user], time.Now())
}

func (a *Auth) user(w http.ResponseWriter, r *http.Request) {
	q, ok := read(w, r)
	if !ok {
		return
	}
	if q.Username == "" || q.Password == "" || a.tooMany(q.Username) {
		a.LoginsRefused.Add(1)
		write(w, false, "refused")
		return
	}
	if q.Username == a.CollectorUser {
		want := a.CollectorPass()
		if want != "" && subtle.ConstantTimeCompare([]byte(q.Password), []byte(want)) == 1 {
			a.LoginsOK.Add(1)
			write(w, true, "")
			return
		}
		a.failed(q.Username)
		a.LoginsRefused.Add(1)
		log.Printf("broker: collector login refused (client %q)", q.ClientID)
		write(w, false, "refused")
		return
	}
	if IDRe.MatchString(q.Username) && !strings.HasPrefix(q.Username, "sim-") {
		if h, ok := a.St.ReceiverLoginHash(q.Username); ok && subtle.ConstantTimeCompare(Hash(q.Password), h) == 1 {
			a.St.TouchReceiverAuth(q.Username)
			a.LoginsOK.Add(1)
			write(w, true, "")
			return
		}
	}
	a.failed(q.Username)
	a.LoginsRefused.Add(1)
	log.Printf("broker: login refused for %q (client %q)", q.Username, q.ClientID)
	write(w, false, "refused")
}

func (a *Auth) acl(w http.ResponseWriter, r *http.Request) {
	q, ok := read(w, r)
	if !ok {
		return
	}
	if allowed, why := a.Allowed(q.Username, q.Topic, q.Acc); !allowed {
		a.TopicsDenied.Add(1)
		log.Printf("broker: %s denied %q (acc %d): %s", q.Username, q.Topic, q.Acc, why)
		write(w, false, why)
		return
	}
	write(w, true, "")
}

// Allowed is the topic rule, kept apart from HTTP so it can be tested directly.
func (a *Auth) Allowed(user, topic string, acc int) (bool, string) {
	if user == "" || topic == "" || strings.HasPrefix(topic, "$") {
		return false, "no"
	}
	if user == a.CollectorUser {
		if acc != accRead && acc != accSubscribe {
			return false, "the collector only reads"
		}
		// A subscribe topic is a filter: it must stay inside <prefix>/.
		first, _, _ := strings.Cut(topic, "/")
		if first != a.Prefix {
			return false, "outside " + a.Prefix + "/"
		}
		return true, ""
	}
	if acc != accWrite {
		return false, "receivers only publish"
	}
	if strings.ContainsAny(topic, "+#") {
		return false, "no wildcards"
	}
	// The login must still exist: revoking it stops publishing at once.
	if _, ok := a.St.ReceiverLoginHash(user); !ok {
		return false, "no login"
	}
	base := a.Prefix + "/" + user + "/"
	if topic == base+"packets" || topic == base+"status" {
		return true, ""
	}
	return false, "a receiver may only publish its own packets and status"
}
