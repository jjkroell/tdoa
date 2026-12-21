package store

import (
	"database/sql"
	"errors"
	"time"
)

type User struct {
	ID           int64  `json:"id"`
	Username     string `json:"username"`
	PwHash       string `json:"-"`
	Role         string `json:"role"`
	TOTPSecret   string `json:"-"` // sealed
	TOTPOn       bool   `json:"totpOn"`
	TOTPLastStep int64  `json:"-"`
	Disabled     bool   `json:"disabled"`
	MustChange   bool   `json:"mustChange"`
	Failed       int    `json:"failed"`
	LockedUntil  int64  `json:"lockedUntil"`
	Created      int64  `json:"created"`
	LastLogin    int64  `json:"lastLogin"`
}

const userCols = `id,username,pw_hash,role,totp_secret,totp_on,totp_last_step,disabled,must_change,failed,locked_until,created,last_login`

func scanUser(sc interface{ Scan(...any) error }) (User, error) {
	var u User
	err := sc.Scan(&u.ID, &u.Username, &u.PwHash, &u.Role, &u.TOTPSecret, &u.TOTPOn, &u.TOTPLastStep, &u.Disabled, &u.MustChange,
		&u.Failed, &u.LockedUntil, &u.Created, &u.LastLogin)
	return u, err
}

func (s *Store) migrateUsers() {
	s.DB.Exec(`ALTER TABLE users ADD COLUMN must_change INTEGER NOT NULL DEFAULT 0`) // ignored once present
}

func (s *Store) UserByName(name string) (User, error) {
	return scanUser(s.DB.QueryRow(`SELECT `+userCols+` FROM users WHERE username=?`, name))
}

func (s *Store) UserByID(id int64) (User, error) {
	return scanUser(s.DB.QueryRow(`SELECT `+userCols+` FROM users WHERE id=?`, id))
}

func (s *Store) Users() ([]User, error) {
	rows, err := s.DB.Query(`SELECT ` + userCols + ` FROM users ORDER BY username`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *Store) CountAdmins() int {
	var n int
	s.DB.QueryRow(`SELECT COUNT(*) FROM users WHERE role='admin' AND disabled=0`).Scan(&n)
	return n
}

func (s *Store) CreateUser(name, hash, role string, mustChange bool) (int64, error) {
	res, err := s.DB.Exec(`INSERT INTO users(username,pw_hash,role,must_change,created) VALUES(?,?,?,?,?)`, name, hash, role, mustChange, now())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) SetPassword(id int64, hash string, mustChange bool) error {
	_, err := s.DB.Exec(`UPDATE users SET pw_hash=?, must_change=?, failed=0, locked_until=0 WHERE id=?`, hash, mustChange, id)
	return err
}

// ResetTOTP clears a user's second factor; they enrol again at next login.
func (s *Store) ResetTOTP(id int64) error {
	_, err := s.DB.Exec(`UPDATE users SET totp_secret='', totp_on=0, totp_last_step=0 WHERE id=?`, id)
	return err
}

func (s *Store) SetTOTPSecret(id int64, sealed string) error {
	_, err := s.DB.Exec(`UPDATE users SET totp_secret=?, totp_on=0 WHERE id=? AND totp_on=0`, sealed, id)
	return err
}

// UseTOTPStep records an accepted code. It fails if a newer step was used
// meanwhile, so two requests cannot spend the same code.
func (s *Store) UseTOTPStep(id, step int64) error {
	res, err := s.DB.Exec(`UPDATE users SET totp_on=1, totp_last_step=?, failed=0, locked_until=0, last_login=? WHERE id=? AND totp_last_step<?`, step, now(), id, step)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("code already used")
	}
	return nil
}

// LoginFailed counts a failure and locks the account for a while after
// several: 5 → 1 min, then doubling to at most 1 h.
func (s *Store) LoginFailed(id int64) {
	var failed int
	if err := s.DB.QueryRow(`UPDATE users SET failed=failed+1 WHERE id=? RETURNING failed`, id).Scan(&failed); err != nil {
		return
	}
	if failed >= 5 {
		lock := time.Minute << min(failed-5, 6)
		if lock > time.Hour {
			lock = time.Hour
		}
		s.DB.Exec(`UPDATE users SET locked_until=? WHERE id=?`, time.Now().Add(lock).Unix(), id)
	}
}

func (s *Store) SetUserRole(id int64, role string) error {
	_, err := s.DB.Exec(`UPDATE users SET role=? WHERE id=?`, role, id)
	return err
}

func (s *Store) SetUserDisabled(id int64, off bool) error {
	_, err := s.DB.Exec(`UPDATE users SET disabled=? WHERE id=?`, off, id)
	if err == nil && off {
		s.DeleteSessions(id)
	}
	return err
}

func (s *Store) DeleteUser(id int64) error {
	_, err := s.DB.Exec(`DELETE FROM users WHERE id=?`, id)
	return err
}

func (s *Store) Unlock(id int64) error {
	_, err := s.DB.Exec(`UPDATE users SET failed=0, locked_until=0 WHERE id=?`, id)
	return err
}

// ---------- sessions ----------

type Session struct {
	TokenHash []byte
	UserID    int64
	Stage     string
	CSRF      string
	Created   int64
	LastSeen  int64
	Expires   int64
	IP, UA    string
}

func (s *Store) CreateSession(se Session) error {
	_, err := s.DB.Exec(`INSERT INTO sessions(token_hash,user_id,stage,csrf,created,last_seen,expires,ip,ua) VALUES(?,?,?,?,?,?,?,?,?)`,
		se.TokenHash, se.UserID, se.Stage, se.CSRF, se.Created, se.LastSeen, se.Expires, se.IP, se.UA)
	return err
}

func (s *Store) SessionByHash(h []byte) (Session, error) {
	var se Session
	err := s.DB.QueryRow(`SELECT token_hash,user_id,stage,csrf,created,last_seen,expires,ip,ua FROM sessions WHERE token_hash=?`, h).
		Scan(&se.TokenHash, &se.UserID, &se.Stage, &se.CSRF, &se.Created, &se.LastSeen, &se.Expires, &se.IP, &se.UA)
	if errors.Is(err, sql.ErrNoRows) {
		return se, ErrNoSession
	}
	return se, err
}

var ErrNoSession = errors.New("no session")

func (s *Store) TouchSession(h []byte, t int64) {
	s.DB.Exec(`UPDATE sessions SET last_seen=? WHERE token_hash=?`, t, h)
}

func (s *Store) DeleteSession(h []byte) {
	s.DB.Exec(`DELETE FROM sessions WHERE token_hash=?`, h)
}

func (s *Store) DeleteSessions(userID int64) {
	s.DB.Exec(`DELETE FROM sessions WHERE user_id=?`, userID)
}

func (s *Store) DeleteOtherSessions(userID int64, keep []byte) {
	s.DB.Exec(`DELETE FROM sessions WHERE user_id=? AND token_hash<>?`, userID, keep)
}

func (s *Store) PruneSessions() {
	s.DB.Exec(`DELETE FROM sessions WHERE expires<?`, now())
}

type SessionInfo struct {
	User     string `json:"user"`
	Created  int64  `json:"created"`
	LastSeen int64  `json:"lastSeen"`
	IP       string `json:"ip"`
	UA       string `json:"ua"`
	Stage    string `json:"stage"`
}

func (s *Store) Sessions() ([]SessionInfo, error) {
	rows, err := s.DB.Query(`SELECT u.username, s.created, s.last_seen, s.ip, s.ua, s.stage FROM sessions s JOIN users u ON u.id=s.user_id WHERE s.expires>? ORDER BY s.last_seen DESC`, now())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SessionInfo
	for rows.Next() {
		var si SessionInfo
		rows.Scan(&si.User, &si.Created, &si.LastSeen, &si.IP, &si.UA, &si.Stage)
		out = append(out, si)
	}
	return out, rows.Err()
}
