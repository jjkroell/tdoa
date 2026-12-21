package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"tdoaweb/internal/ingest"
)

// Hub fans live updates out to open browsers.
type Hub struct {
	mu   sync.Mutex
	subs map[chan []byte]struct{}
}

func NewHub() *Hub { return &Hub{subs: map[chan []byte]struct{}{}} }

func (h *Hub) Publish(l ingest.Live) {
	b, err := json.Marshal(l)
	if err != nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.subs {
		select {
		case c <- b:
		default: // a slow browser misses updates rather than stalling ingest
		}
	}
}

func (h *Hub) Count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs)
}

func (h *Hub) sub() chan []byte {
	c := make(chan []byte, 128)
	h.mu.Lock()
	h.subs[c] = struct{}{}
	h.mu.Unlock()
	return c
}

func (h *Hub) unsub(c chan []byte) {
	h.mu.Lock()
	delete(h.subs, c)
	h.mu.Unlock()
}

// handleStream is a Server-Sent Events feed. It re-checks the session every
// minute and ends when it is gone, so signing out (or being disabled)
// closes open feeds.
func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		jsonErr(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	u := userOf(r)
	s.streamsMu.Lock()
	if s.streams[u.Username] >= 6 {
		s.streamsMu.Unlock()
		jsonErr(w, http.StatusTooManyRequests, "too many open feeds")
		return
	}
	s.streams[u.Username]++
	s.streamsMu.Unlock()
	defer func() {
		s.streamsMu.Lock()
		s.streams[u.Username]--
		s.streamsMu.Unlock()
	}()
	sim := wantSim(r)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	c := s.hub.sub()
	defer s.hub.unsub(c)
	fmt.Fprint(w, "retry: 5000\n\n")
	fl.Flush()
	ping := time.NewTicker(20 * time.Second)
	check := time.NewTicker(time.Minute)
	defer ping.Stop()
	defer check.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case b := <-c:
			var l struct {
				Sim bool `json:"sim"`
			}
			json.Unmarshal(b, &l)
			if l.Sim != sim {
				continue
			}
			fmt.Fprintf(w, "data: %s\n\n", b)
			fl.Flush()
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n")
			fl.Flush()
		case <-check.C:
			if se, _, err := s.session(r); err != nil || se.Stage != "full" {
				fmt.Fprint(w, "event: bye\ndata: {}\n\n")
				fl.Flush()
				return
			}
		}
	}
}
