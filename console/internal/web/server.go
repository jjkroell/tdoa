// Package web serves the public project page and the private TDOA console.
//
// Security model, in short:
//   - Everything except the public narrative page, the downloads and the
//     login page needs a full session: the console's HTML/JS, the API, the
//     live stream and the map tiles alike.
//   - A full session needs a password AND a TOTP code. Every account must
//     enrol a second factor before it can see anything.
//   - Session cookies are __Host-, Secure, HttpOnly, SameSite=Strict; the
//     server keeps only SHA-256 of the token. Idle 2 h, absolute 24 h.
//   - State-changing requests need the session's CSRF token in a header, a
//     same-origin Origin, and JSON bodies.
//   - Strict CSP with no inline script, no third-party origins at all: map
//     tiles are fetched and cached by the server, so browsers never tell a
//     tile provider which areas are being looked at.
//   - Rate limits per IP and per account, lockout with back-off, generic
//     login errors, an audit log of logins and admin actions.
package web

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"tdoaweb/internal/auth"
	"tdoaweb/internal/engine"
	"tdoaweb/internal/ingest"
	"tdoaweb/internal/sim"
	"tdoaweb/internal/store"
)

//go:embed app auth
var assets embed.FS

type Config struct {
	SiteDir       string
	TileCache     string
	TrustProxy    bool     // take CF-Connecting-IP from loopback peers (the tunnel daemon)
	AllowOrigins  []string // extra origins allowed to POST (besides the request's own host)
	Version       string
	InsecureLocal bool   // dev only: plain-HTTP cookie without __Host-
	BrokerURL     string // the console's own broker as receivers reach it; "" = logins not offered
}

type Server struct {
	cfg    Config
	st     *store.Store
	seal   *auth.Sealer
	eng    *engine.Engine
	in     *ingest.Ingest
	sim    *sim.Sim
	mqtt   *ingest.MQTTState
	hub    *Hub
	tiles  *tileProxy
	mux    *http.ServeMux
	ipLim  *auth.Limiter
	logLim *auth.Limiter
	start  time.Time

	streamsMu sync.Mutex
	streams   map[string]int
}

func New(cfg Config, st *store.Store, seal *auth.Sealer, eng *engine.Engine, in *ingest.Ingest, sm *sim.Sim, ms *ingest.MQTTState, hub *Hub) *Server {
	s := &Server{cfg: cfg, st: st, seal: seal, eng: eng, in: in, sim: sm, mqtt: ms, hub: hub,
		ipLim: auth.NewLimiter(900, 300), logLim: auth.NewLimiter(20, 10), start: time.Now(), streams: map[string]int{}}
	s.tiles = newTileProxy(cfg.TileCache)
	s.routes()
	return s
}

func (s *Server) routes() {
	m := http.NewServeMux()
	// Public.
	m.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok\n")) })
	m.HandleFunc("GET /login", s.serveAsset("auth/login.html"))
	m.HandleFunc("GET /auth/{file}", s.authAsset)
	m.HandleFunc("POST /api/auth/login", s.handleLogin)
	m.HandleFunc("GET /api/auth/enroll", s.withSession("password", s.handleEnrollGet))
	m.HandleFunc("POST /api/auth/totp", s.withSession("password", s.handleTOTP))
	m.HandleFunc("POST /api/auth/logout", s.handleLogout)
	m.HandleFunc("GET /api/auth/me", s.handleMe)

	// Private: the console itself.
	m.HandleFunc("GET /app", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/app/", http.StatusFound) })
	m.HandleFunc("GET /app/{path...}", s.appAsset)
	m.HandleFunc("GET /tiles/{style}/{z}/{x}/{y}", s.full("viewer", s.tiles.serve))

	// Private API.
	v, a := "viewer", "admin"
	m.HandleFunc("POST /api/account/password", s.full(v, s.handleChangePassword))
	m.HandleFunc("POST /api/account/logout-others", s.full(v, s.handleLogoutOthers))
	m.HandleFunc("GET /api/summary", s.full(v, s.handleSummary))
	m.HandleFunc("GET /api/receivers", s.full(v, s.handleReceivers))
	m.HandleFunc("GET /api/receivers/{id}", s.full(v, s.handleReceiver))
	m.HandleFunc("GET /api/receivers/{id}/history", s.full(v, s.handleReceiverHistory))
	m.HandleFunc("PATCH /api/receivers/{id}", s.full(a, s.handleReceiverEdit))
	m.HandleFunc("POST /api/receivers", s.full(a, s.handleReceiverCreate))
	m.HandleFunc("POST /api/receivers/{id}/login", s.full(a, s.handleReceiverLogin))
	m.HandleFunc("DELETE /api/receivers/{id}/login", s.full(a, s.handleReceiverRevoke))
	m.HandleFunc("DELETE /api/receivers/{id}", s.full(a, s.handleReceiverRemove))
	m.HandleFunc("GET /api/nodes", s.full(v, s.handleNodes))
	m.HandleFunc("GET /api/nodes/{key}", s.full(v, s.handleNode))
	m.HandleFunc("POST /api/nodes/{key}/reference", s.full(a, s.handleReference))
	m.HandleFunc("POST /api/nodes/{key}/recompute", s.full(a, s.handleRecompute))
	m.HandleFunc("GET /api/nodes/{key}/heat", s.full(v, s.handleNodeHeat))
	m.HandleFunc("GET /api/heat", s.full(v, s.handleGlobalHeat))
	m.HandleFunc("GET /api/events", s.full(v, s.handleEvents))
	m.HandleFunc("GET /api/events/{id}/geometry", s.full(v, s.handleGeometry))
	m.HandleFunc("GET /api/calibration", s.full(a, s.handleCalibration))
	m.HandleFunc("POST /api/calibration/apply", s.full(a, s.handleCalibrationApply))
	m.HandleFunc("POST /api/calibration/auto", s.full(a, s.handleCalibrationAuto))
	m.HandleFunc("GET /api/settings", s.full(a, s.handleSettings))
	m.HandleFunc("POST /api/settings", s.full(a, s.handleSettingsSave))
	m.HandleFunc("GET /api/system", s.full(a, s.handleSystem))
	m.HandleFunc("GET /api/users", s.full(a, s.handleUsers))
	m.HandleFunc("POST /api/users", s.full(a, s.handleUserCreate))
	m.HandleFunc("POST /api/users/{id}/{action}", s.full(a, s.handleUserAction))
	m.HandleFunc("GET /api/audit", s.full(a, s.handleAudit))
	m.HandleFunc("GET /api/sessions", s.full(a, s.handleSessions))
	m.HandleFunc("GET /api/sim", s.full(v, s.handleSim))
	m.HandleFunc("POST /api/sim/{action}", s.full(a, s.handleSimAction))
	m.HandleFunc("GET /api/stream", s.full(v, s.handleStream))
	m.HandleFunc("GET /api/", func(w http.ResponseWriter, r *http.Request) { jsonErr(w, http.StatusNotFound, "not found") })

	// Public project page and downloads.
	m.HandleFunc("GET /", s.site)
	s.mux = m
}

// ServeHTTP adds security headers and the per-IP limit around everything.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data: blob:; "+
		"connect-src 'self'; font-src 'self'; manifest-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Permissions-Policy", "geolocation=(), camera=(), microphone=(), payment=(), usb=(), serial=()")
	h.Set("X-Robots-Tag", "noindex, nofollow, noarchive")
	h.Set("Strict-Transport-Security", "max-age=31536000")
	if !s.ipLim.Allow(s.clientIP(r)) {
		h.Set("Retry-After", "30")
		jsonErr(w, http.StatusTooManyRequests, "slow down")
		return
	}
	if r.ContentLength > 64<<10 {
		jsonErr(w, http.StatusRequestEntityTooLarge, "too large")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	s.mux.ServeHTTP(w, r)
}

// clientIP is the peer, or the address Cloudflare reports when the peer is
// the local tunnel daemon.
func (s *Server) clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if s.cfg.TrustProxy {
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			// Cloudflare sets (and overwrites) CF-Connecting-IP. X-Forwarded-For
			// is not used: its first entry is whatever the client sent.
			if v := r.Header.Get("CF-Connecting-IP"); net.ParseIP(v) != nil {
				return v
			}
		}
	}
	return host
}

// ---------- responses ----------

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(true)
	enc.Encode(v)
}

func jsonErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func serverErr(w http.ResponseWriter, err error) {
	log.Printf("web: %v", err)
	jsonErr(w, http.StatusInternalServerError, "server error")
}

// readJSON decodes a JSON body strictly.
func readJSON(r *http.Request, v any) error {
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if ct != "application/json" {
		return errors.New("send JSON")
	}
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return errors.New("bad JSON")
	}
	if d.More() {
		return errors.New("bad JSON")
	}
	return nil
}

// sameOrigin rejects cross-site requests. Browsers always send Origin on
// POST/PATCH/DELETE; anything else (or a foreign origin) is refused.
func (s *Server) sameOrigin(r *http.Request) bool {
	if sf := r.Header.Get("Sec-Fetch-Site"); sf != "" && sf != "same-origin" {
		return false
	}
	o := r.Header.Get("Origin")
	if o == "" {
		return false
	}
	u, err := url.Parse(o)
	if err != nil {
		return false
	}
	if u.Host == r.Host {
		return true
	}
	for _, a := range s.cfg.AllowOrigins {
		if strings.EqualFold(a, o) {
			return true
		}
	}
	return false
}

// ---------- static ----------

func (s *Server) serveAsset(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.writeAsset(w, r, name)
	}
}

func (s *Server) writeAsset(w http.ResponseWriter, r *http.Request, name string) {
	b, err := assets.ReadFile(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	ct := mime.TypeByExtension(path.Ext(name))
	if ct == "" {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "no-cache")
	w.Write(b)
}

func (s *Server) authAsset(w http.ResponseWriter, r *http.Request) {
	f := r.PathValue("file")
	if strings.Contains(f, "..") || strings.Contains(f, "/") {
		http.NotFound(w, r)
		return
	}
	s.writeAsset(w, r, "auth/"+f)
}

// appAsset serves the console only to a full session; anyone else is sent
// to the login page and never sees its code.
func (s *Server) appAsset(w http.ResponseWriter, r *http.Request) {
	sess, _, err := s.session(r)
	if err != nil || sess.Stage != "full" {
		if p := r.PathValue("path"); p == "" || p == "index.html" {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		http.Error(w, "sign in first", http.StatusUnauthorized)
		return
	}
	p := r.PathValue("path")
	if p == "" {
		p = "index.html"
	}
	clean := path.Clean("/" + p)[1:]
	if _, err := fs.Stat(assets, "app/"+clean); err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "private, no-cache")
	s.writeAsset(w, r, "app/"+clean)
}

// site serves the public narrative page and downloads from SiteDir.
func (s *Server) site(w http.ResponseWriter, r *http.Request) {
	if s.cfg.SiteDir == "" {
		http.NotFound(w, r)
		return
	}
	p := path.Clean("/" + r.URL.Path)
	if p == "/" {
		p = "/index.html"
	}
	full := filepath.Join(s.cfg.SiteDir, filepath.FromSlash(p))
	if !strings.HasPrefix(full, filepath.Clean(s.cfg.SiteDir)+string(filepath.Separator)) {
		http.NotFound(w, r)
		return
	}
	st, err := os.Lstat(full)
	if err != nil || !st.Mode().IsRegular() || strings.HasPrefix(filepath.Base(full), ".") {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(full)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	if strings.HasPrefix(p, "/files/") {
		w.Header().Set("Content-Disposition", "attachment; filename=\""+strings.ReplaceAll(filepath.Base(full), "\"", "")+"\"")
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, filepath.Base(full), st.ModTime(), f)
}

// ---------- housekeeping ----------

// Housekeep prunes sessions and old data once an hour.
func (s *Server) Housekeep(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		s.st.PruneSessions()
		single := int(s.st.SettingFloat("retention.single_days", 14))
		all := int(s.st.SettingFloat("retention.all_days", 120))
		if err := s.st.Prune(max(1, single), max(7, all)); err != nil {
			log.Printf("prune: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

var _ = io.EOF
