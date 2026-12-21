package web

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"tdoaweb/internal/auth"
	"tdoaweb/internal/store"
)

const (
	pwStageLife = 5 * time.Minute
	idleLife    = 2 * time.Hour
	maxLife     = 24 * time.Hour
)

func (s *Server) cookieName() string {
	if s.cfg.InsecureLocal {
		return "tdoa_s"
	}
	return "__Host-tdoa_s"
}

func (s *Server) setCookie(w http.ResponseWriter, token string, life time.Duration) {
	c := &http.Cookie{Name: s.cookieName(), Value: token, Path: "/", HttpOnly: true, Secure: !s.cfg.InsecureLocal,
		SameSite: http.SameSiteStrictMode}
	if life > 0 {
		c.MaxAge = int(life.Seconds())
	} else {
		c.MaxAge = -1
	}
	http.SetCookie(w, c)
}

type ctxKey int

const (
	keySession ctxKey = iota
	keyUser
)

// session looks up the caller's session and enforces its lifetimes.
func (s *Server) session(r *http.Request) (store.Session, store.User, error) {
	c, err := r.Cookie(s.cookieName())
	if err != nil || len(c.Value) < 40 || len(c.Value) > 60 {
		return store.Session{}, store.User{}, store.ErrNoSession
	}
	h := auth.HashToken(c.Value)
	se, err := s.st.SessionByHash(h)
	if err != nil {
		return se, store.User{}, err
	}
	now := time.Now().Unix()
	idle := int64(idleLife.Seconds())
	if se.Stage == "password" {
		idle = int64(pwStageLife.Seconds())
	}
	if now > se.Expires || now-se.LastSeen > idle {
		s.st.DeleteSession(h)
		return se, store.User{}, store.ErrNoSession
	}
	u, err := s.st.UserByID(se.UserID)
	if err != nil || u.Disabled {
		s.st.DeleteSession(h)
		return se, u, store.ErrNoSession
	}
	if now-se.LastSeen > 60 {
		s.st.TouchSession(h, now)
	}
	return se, u, nil
}

func (s *Server) newSession(w http.ResponseWriter, r *http.Request, u store.User, stage string) error {
	tok, h := auth.NewToken()
	csrf, _ := auth.NewToken()
	life := maxLife
	if stage == "password" {
		life = pwStageLife
	}
	now := time.Now().Unix()
	ua := r.UserAgent()
	if len(ua) > 160 {
		ua = ua[:160]
	}
	if err := s.st.CreateSession(store.Session{TokenHash: h, UserID: u.ID, Stage: stage, CSRF: csrf, Created: now, LastSeen: now,
		Expires: now + int64(life.Seconds()), IP: s.clientIP(r), UA: ua}); err != nil {
		return err
	}
	s.setCookie(w, tok, life)
	return nil
}

// withSession requires a session of exactly the given stage (used by the
// second login step), plus CSRF and origin checks on non-GET requests.
func (s *Server) withSession(stage string, h func(http.ResponseWriter, *http.Request, store.Session, store.User)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		se, u, err := s.session(r)
		if err != nil || se.Stage != stage {
			jsonErr(w, http.StatusUnauthorized, "sign in again")
			return
		}
		if r.Method != http.MethodGet && (!s.sameOrigin(r) || !csrfOK(r, se)) {
			jsonErr(w, http.StatusForbidden, "request refused")
			return
		}
		h(w, r, se, u)
	}
}

func csrfOK(r *http.Request, se store.Session) bool {
	got := r.Header.Get("X-CSRF")
	return got != "" && len(got) == len(se.CSRF) && constEq(got, se.CSRF)
}

func constEq(a, b string) bool {
	var v byte
	for i := 0; i < len(a); i++ {
		v |= a[i] ^ b[i]
	}
	return v == 0
}

// full requires a fully signed-in session with at least role. Admins may do
// everything viewers may.
func (s *Server) full(role string, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		se, u, err := s.session(r)
		if err != nil || se.Stage != "full" {
			jsonErr(w, http.StatusUnauthorized, "sign in")
			return
		}
		if role == "admin" && u.Role != "admin" {
			jsonErr(w, http.StatusForbidden, "admins only")
			return
		}
		if u.MustChange && !strings.HasPrefix(r.URL.Path, "/api/account/") && r.URL.Path != "/api/auth/me" {
			jsonErr(w, http.StatusForbidden, "change your password first")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && (!s.sameOrigin(r) || !csrfOK(r, se)) {
			jsonErr(w, http.StatusForbidden, "request refused")
			return
		}
		ctx := context.WithValue(r.Context(), keySession, se)
		ctx = context.WithValue(ctx, keyUser, u)
		h(w, r.WithContext(ctx))
	}
}

func userOf(r *http.Request) store.User {
	u, _ := r.Context().Value(keyUser).(store.User)
	return u
}

func sessionOf(r *http.Request) store.Session {
	se, _ := r.Context().Value(keySession).(store.Session)
	return se
}

// ---------- login ----------

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	ip := s.clientIP(r)
	if !s.sameOrigin(r) {
		jsonErr(w, http.StatusForbidden, "request refused")
		return
	}
	if !s.logLim.Allow(ip) {
		s.st.Audit("", ip, "login.ratelimited", "")
		jsonErr(w, http.StatusTooManyRequests, "too many attempts; wait a minute")
		return
	}
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := readJSON(r, &body); err != nil || len(body.Username) > 64 || len(body.Password) > 256 {
		jsonErr(w, http.StatusBadRequest, "bad request")
		return
	}
	u, err := s.st.UserByName(strings.TrimSpace(body.Username))
	hash := ""
	if err == nil {
		hash = u.PwHash
	}
	ok := auth.CheckPassword(hash, body.Password) // runs even for unknown users
	fail := func(why string) {
		s.st.Audit(trimName(body.Username), ip, "login.fail", why)
		time.Sleep(300 * time.Millisecond)
		jsonErr(w, http.StatusUnauthorized, "wrong username or password")
	}
	switch {
	case err != nil:
		fail("unknown user")
		return
	case u.Disabled:
		fail("disabled")
		return
	case u.LockedUntil > time.Now().Unix():
		fail("locked")
		return
	case !ok:
		s.st.LoginFailed(u.ID)
		fail("bad password")
		return
	}
	if err := s.newSession(w, r, u, "password"); err != nil {
		serverErr(w, err)
		return
	}
	next := "totp"
	if !u.TOTPOn {
		next = "enroll"
	}
	writeJSON(w, map[string]any{"next": next, "csrf": s.csrfFromCookie(w)})
}

func trimName(n string) string {
	if len(n) > 40 {
		return n[:40]
	}
	return n
}

// csrfFromCookie returns the CSRF of the session just set on w.
func (s *Server) csrfFromCookie(w http.ResponseWriter) string {
	for _, sc := range w.Header().Values("Set-Cookie") {
		if strings.HasPrefix(sc, s.cookieName()+"=") {
			tok := strings.SplitN(strings.TrimPrefix(sc, s.cookieName()+"="), ";", 2)[0]
			if se, err := s.st.SessionByHash(auth.HashToken(tok)); err == nil {
				return se.CSRF
			}
		}
	}
	return ""
}

func (s *Server) handleEnrollGet(w http.ResponseWriter, r *http.Request, se store.Session, u store.User) {
	if u.TOTPOn {
		jsonErr(w, http.StatusConflict, "already enrolled")
		return
	}
	secret := ""
	if u.TOTPSecret != "" {
		secret, _ = s.seal.Open(u.TOTPSecret)
	}
	if secret == "" {
		secret = auth.NewTOTPSecret()
		if err := s.st.SetTOTPSecret(u.ID, s.seal.Seal(secret)); err != nil {
			serverErr(w, err)
			return
		}
	}
	writeJSON(w, map[string]string{"secret": secret, "uri": auth.TOTPURI("TDOA", u.Username, secret)})
}

func (s *Server) handleTOTP(w http.ResponseWriter, r *http.Request, se store.Session, u store.User) {
	ip := s.clientIP(r)
	if !s.logLim.Allow(ip) {
		jsonErr(w, http.StatusTooManyRequests, "too many attempts; wait a minute")
		return
	}
	var body struct {
		Code string `json:"code"`
	}
	if err := readJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "bad request")
		return
	}
	if u.LockedUntil > time.Now().Unix() {
		jsonErr(w, http.StatusUnauthorized, "wrong code")
		return
	}
	secret, err := s.seal.Open(u.TOTPSecret)
	if err != nil || secret == "" {
		jsonErr(w, http.StatusConflict, "set up your authenticator first")
		return
	}
	step, ok := auth.CheckTOTP(secret, body.Code, time.Now(), u.TOTPLastStep)
	if !ok {
		s.st.LoginFailed(u.ID)
		s.st.Audit(u.Username, ip, "login.totp_fail", "")
		time.Sleep(300 * time.Millisecond)
		jsonErr(w, http.StatusUnauthorized, "wrong code")
		return
	}
	if err := s.st.UseTOTPStep(u.ID, step); err != nil {
		jsonErr(w, http.StatusUnauthorized, "that code was already used; wait for the next one")
		return
	}
	// New token for the full session: the password-stage token dies here.
	s.st.DeleteSession(se.TokenHash)
	if err := s.newSession(w, r, u, "full"); err != nil {
		serverErr(w, err)
		return
	}
	action := "login.ok"
	if !u.TOTPOn {
		action = "login.ok+enrolled"
	}
	s.st.Audit(u.Username, ip, action, "")
	writeJSON(w, map[string]any{"ok": true, "mustChange": u.MustChange})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	se, u, err := s.session(r)
	if err == nil {
		if !s.sameOrigin(r) || !csrfOK(r, se) {
			jsonErr(w, http.StatusForbidden, "request refused")
			return
		}
		s.st.DeleteSession(se.TokenHash)
		s.st.Audit(u.Username, s.clientIP(r), "logout", "")
	}
	s.setCookie(w, "", 0)
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	se, u, err := s.session(r)
	if err != nil {
		jsonErr(w, http.StatusUnauthorized, "sign in")
		return
	}
	writeJSON(w, map[string]any{"user": u.Username, "role": u.Role, "stage": se.Stage, "csrf": se.CSRF,
		"mustChange": u.MustChange, "expires": se.Expires, "version": s.cfg.Version, "brokerUrl": s.cfg.BrokerURL})
}

func (s *Server) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	u, se := userOf(r), sessionOf(r)
	var body struct {
		Current string `json:"current"`
		New     string `json:"new"`
	}
	if err := readJSON(r, &body); err != nil {
		jsonErr(w, http.StatusBadRequest, "bad request")
		return
	}
	if !auth.CheckPassword(u.PwHash, body.Current) {
		s.st.LoginFailed(u.ID)
		jsonErr(w, http.StatusForbidden, "current password is wrong")
		return
	}
	if p := auth.PasswordProblem(body.New, u.Username); p != "" {
		jsonErr(w, http.StatusBadRequest, "new password: "+p)
		return
	}
	if body.New == body.Current {
		jsonErr(w, http.StatusBadRequest, "new password must differ")
		return
	}
	h, err := auth.HashPassword(body.New)
	if err != nil {
		serverErr(w, err)
		return
	}
	if err := s.st.SetPassword(u.ID, h, false); err != nil {
		serverErr(w, err)
		return
	}
	s.st.DeleteOtherSessions(u.ID, se.TokenHash)
	s.st.Audit(u.Username, s.clientIP(r), "account.password", "other sessions signed out")
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) handleLogoutOthers(w http.ResponseWriter, r *http.Request) {
	u, se := userOf(r), sessionOf(r)
	s.st.DeleteOtherSessions(u.ID, se.TokenHash)
	s.st.Audit(u.Username, s.clientIP(r), "account.logout_others", "")
	writeJSON(w, map[string]bool{"ok": true})
}

var errStop = errors.New("stop")
