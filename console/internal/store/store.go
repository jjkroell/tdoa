// Package store keeps everything the TDOA system knows in one SQLite file.
// It holds people's receiver positions and node locations: the file is
// created 0600 inside a 0700 directory and is never served directly.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

type Store struct {
	DB *sql.DB
}

const schema = `
CREATE TABLE IF NOT EXISTS receivers (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL DEFAULT '',
  sim INTEGER NOT NULL DEFAULT 0,
  enabled INTEGER NOT NULL DEFAULT 1,
  lat REAL, lon REAL, alt REAL,
  pos_fixed INTEGER NOT NULL DEFAULT 0,      -- admin set the position; GPS reports no longer move it
  offset_ns REAL NOT NULL DEFAULT 0,          -- calibration: subtracted from its times
  first_seen INTEGER NOT NULL, last_seen INTEGER NOT NULL,
  last_status INTEGER NOT NULL DEFAULT 0,
  status TEXT NOT NULL DEFAULT '{}',
  hw TEXT NOT NULL DEFAULT '', fw TEXT NOT NULL DEFAULT '',
  locked INTEGER NOT NULL DEFAULT 0, sats INTEGER NOT NULL DEFAULT 0,
  clock_ppm REAL, source TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS events (
  id INTEGER PRIMARY KEY,
  t_ns INTEGER NOT NULL,                      -- earliest arrival, ns since 1970
  node TEXT,                                  -- transmitter identity key, if known
  id_bytes INTEGER NOT NULL DEFAULT 0,
  payload_type INTEGER NOT NULL, route INTEGER NOT NULL,
  n_rx INTEGER NOT NULL,
  len INTEGER NOT NULL,
  sim INTEGER NOT NULL DEFAULT 0,
  fix_lat REAL, fix_lon REAL, fix_rms_ns REAL
);
CREATE INDEX IF NOT EXISTS events_t ON events(t_ns);
CREATE INDEX IF NOT EXISTS events_node ON events(node, t_ns);
CREATE TABLE IF NOT EXISTS arrivals (
  event_id INTEGER NOT NULL REFERENCES events(id) ON DELETE CASCADE,
  receiver TEXT NOT NULL,
  t_ns INTEGER NOT NULL, h_ns INTEGER,
  per INTEGER, fe REAL, snr REAL, rssi REAL, tc REAL,
  PRIMARY KEY (event_id, receiver)
);
CREATE INDEX IF NOT EXISTS arrivals_rx ON arrivals(receiver, t_ns);
CREATE TABLE IF NOT EXISTS raws (
  event_id INTEGER PRIMARY KEY REFERENCES events(id) ON DELETE CASCADE,
  raw BLOB NOT NULL
);
CREATE TABLE IF NOT EXISTS directory (           -- every node heard advertising, with what it claims
  pubkey TEXT PRIMARY KEY, name TEXT NOT NULL DEFAULT '', role TEXT NOT NULL DEFAULT '',
  adv_lat REAL, adv_lon REAL, last_advert INTEGER NOT NULL, sim INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS nodes (               -- transmitters the receivers have timed
  key TEXT PRIMARY KEY,                          -- pk:<64 hex> or pfx:<hex>
  prefix TEXT NOT NULL, id_bytes INTEGER NOT NULL,
  first_seen INTEGER NOT NULL, last_seen INTEGER NOT NULL,
  events INTEGER NOT NULL DEFAULT 0, multi INTEGER NOT NULL DEFAULT 0,
  sim INTEGER NOT NULL DEFAULT 0,
  reference INTEGER NOT NULL DEFAULT 0, ref_lat REAL, ref_lon REAL,
  est_lat REAL, est_lon REAL, est_radius_m REAL, est_mass REAL, est_events INTEGER NOT NULL DEFAULT 0,
  est_rx INTEGER NOT NULL DEFAULT 0,             -- separate places it was heard from (receivers, before est.sites)
  est_at INTEGER NOT NULL DEFAULT 0,
  note TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS users (
  id INTEGER PRIMARY KEY,
  username TEXT NOT NULL UNIQUE COLLATE NOCASE,
  pw_hash TEXT NOT NULL,
  role TEXT NOT NULL CHECK (role IN ('admin','viewer')),
  totp_secret TEXT NOT NULL DEFAULT '',
  totp_on INTEGER NOT NULL DEFAULT 0,
  totp_last_step INTEGER NOT NULL DEFAULT 0,
  disabled INTEGER NOT NULL DEFAULT 0,
  failed INTEGER NOT NULL DEFAULT 0, locked_until INTEGER NOT NULL DEFAULT 0,
  created INTEGER NOT NULL, last_login INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS sessions (
  token_hash BLOB PRIMARY KEY,
  user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  stage TEXT NOT NULL CHECK (stage IN ('password','full')),
  csrf TEXT NOT NULL,
  created INTEGER NOT NULL, last_seen INTEGER NOT NULL, expires INTEGER NOT NULL,
  ip TEXT NOT NULL DEFAULT '', ua TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS audit (
  id INTEGER PRIMARY KEY, t INTEGER NOT NULL, user TEXT NOT NULL DEFAULT '',
  ip TEXT NOT NULL DEFAULT '', action TEXT NOT NULL, detail TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS audit_t ON audit(t);
CREATE TABLE IF NOT EXISTS settings (k TEXT PRIMARY KEY, v TEXT NOT NULL);
`

// Open creates or opens the database with private permissions.
func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	_ = os.Chmod(filepath.Dir(path), 0o700)
	if f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600); err == nil {
		f.Close()
	}
	_ = os.Chmod(path, 0o600)
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(8000)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("schema: %w", err)
	}
	st := &Store{DB: db}
	st.migrateUsers()
	st.migrateReceivers()
	if err := st.migratePlaces(); err != nil {
		db.Close()
		return nil, fmt.Errorf("places: %w", err)
	}
	// Estimates and fixes from when receivers side by side each counted: redo them once.
	if st.Setting("est.sites", "") == "" {
		st.InvalidateSim(false)
		st.InvalidateSim(true)
		st.SetSetting("est.sites", "1")
	}
	for _, side := range []string{"-wal", "-shm"} {
		_ = os.Chmod(path+side, 0o600)
	}
	return st, nil
}

func (s *Store) Close() error { return s.DB.Close() }

func now() int64 { return time.Now().Unix() }

// ---------- settings ----------

// Setting returns a stored value or def.
func (s *Store) Setting(k, def string) string {
	var v string
	if err := s.DB.QueryRow(`SELECT v FROM settings WHERE k=?`, k).Scan(&v); err != nil {
		return def
	}
	return v
}

func (s *Store) SettingFloat(k string, def float64) float64 {
	if f, err := strconv.ParseFloat(s.Setting(k, ""), 64); err == nil {
		return f
	}
	return def
}

func (s *Store) SetSetting(k, v string) error {
	_, err := s.DB.Exec(`INSERT INTO settings(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, k, v)
	return err
}

// ---------- receivers ----------

type Receiver struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Sim        bool     `json:"sim"`
	Enabled    bool     `json:"enabled"`
	Lat        *float64 `json:"lat,omitempty"`
	Lon        *float64 `json:"lon,omitempty"`
	Alt        *float64 `json:"alt,omitempty"`
	PosFixed   bool     `json:"posFixed"`
	OffsetNs   float64  `json:"offsetNs"`
	FirstSeen  int64    `json:"firstSeen"`
	LastSeen   int64    `json:"lastSeen"`
	LastStatus int64    `json:"lastStatus"`
	Status     string   `json:"-"`
	HW         string   `json:"hw"`
	FW         string   `json:"fw"`
	Locked     bool     `json:"locked"`
	Sats       int      `json:"sats"`
	ClockPPM   *float64 `json:"clockPpm,omitempty"`
	Source     string   `json:"source"`
	// Calibration: when the offset was last set, by what ("auto" or
	// "manual"), and for auto, how many reference arrivals and their spread.
	CalAt  int64   `json:"calAt"`
	CalSrc string  `json:"calSrc"`
	CalN   int     `json:"calN"`
	CalMAD float64 `json:"calMadNs"`
	// Broker login (the console's own broker): whether one exists, when it
	// was issued and when the broker last accepted it.
	Login   bool  `json:"login"`
	LoginAt int64 `json:"loginAt"`
	AuthAt  int64 `json:"authAt"`
	// Removed by an admin with its data kept: hidden from the receiver list
	// and the map, no login, but its past arrivals still count.
	Removed bool `json:"removed"`
}

const rxCols = `id,name,sim,enabled,lat,lon,alt,pos_fixed,offset_ns,first_seen,last_seen,last_status,status,hw,fw,locked,sats,clock_ppm,source,cal_at,cal_src,cal_n,cal_mad,mqtt_hash IS NOT NULL,mqtt_set,mqtt_at,removed`

func scanRx(sc interface{ Scan(...any) error }) (Receiver, error) {
	var r Receiver
	err := sc.Scan(&r.ID, &r.Name, &r.Sim, &r.Enabled, &r.Lat, &r.Lon, &r.Alt, &r.PosFixed, &r.OffsetNs,
		&r.FirstSeen, &r.LastSeen, &r.LastStatus, &r.Status, &r.HW, &r.FW, &r.Locked, &r.Sats, &r.ClockPPM, &r.Source,
		&r.CalAt, &r.CalSrc, &r.CalN, &r.CalMAD, &r.Login, &r.LoginAt, &r.AuthAt, &r.Removed)
	return r, err
}

func (s *Store) migrateReceivers() {
	for _, q := range []string{ // each fails harmlessly once the column exists
		`ALTER TABLE receivers ADD COLUMN cal_at INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE receivers ADD COLUMN cal_src TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE receivers ADD COLUMN cal_n INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE receivers ADD COLUMN cal_mad REAL NOT NULL DEFAULT 0`,
		// Broker login: SHA-256 of a long random password the console issued
		// (NULL = no login), when it was issued, and when the broker last let
		// it in.
		`ALTER TABLE receivers ADD COLUMN mqtt_hash BLOB`,
		`ALTER TABLE receivers ADD COLUMN mqtt_set INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE receivers ADD COLUMN mqtt_at INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE receivers ADD COLUMN removed INTEGER NOT NULL DEFAULT 0`,
	} {
		s.DB.Exec(q)
	}
	// One row per status report (every 30 s): the clock and temperature history.
	s.DB.Exec(`CREATE TABLE IF NOT EXISTS rx_hist(receiver TEXT NOT NULL, t INTEGER NOT NULL, ppm REAL, tc REAL,
	  sats INTEGER NOT NULL DEFAULT 0, locked INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(receiver, t)) WITHOUT ROWID`)
	// Offsets set by hand before calibration was tracked count as manual.
	s.DB.Exec(`UPDATE receivers SET cal_at=?, cal_src='manual' WHERE cal_at=0 AND offset_ns<>0`, now())
	// A "manual" offset of zero came from saving the edit form, which used to send the
	// offset box back unchanged. Treat it as never calibrated, so the first automatic
	// calibration applies in full instead of halfway (it skips moves under 50 ns, so a
	// real offset under ~100 ns was never applied).
	s.DB.Exec(`UPDATE receivers SET cal_at=0, cal_src='' WHERE cal_src='manual' AND offset_ns=0 AND cal_n=0`)
}

// SetCalibration stores a receiver's offset with where it came from.
func (s *Store) SetCalibration(id string, offsetNs float64, src string, n int, mad float64) error {
	_, err := s.DB.Exec(`UPDATE receivers SET offset_ns=?, cal_at=?, cal_src=?, cal_n=?, cal_mad=? WHERE id=?`,
		math.Round(offsetNs), now(), src, n, mad, id)
	return err
}

func (s *Store) Receivers() ([]Receiver, error) {
	rows, err := s.DB.Query(`SELECT ` + rxCols + ` FROM receivers ORDER BY sim, name, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Receiver
	for rows.Next() {
		r, err := scanRx(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) Receiver(id string) (Receiver, error) {
	return scanRx(s.DB.QueryRow(`SELECT `+rxCols+` FROM receivers WHERE id=?`, id))
}

// CreateReceiver adds a live receiver an admin set up ahead of it being heard.
// It starts switched off: its data is stored and its health shown, but it is
// not used for locations until an admin turns it on (Edit…), so a receiver
// with bad timing or a wrong position cannot pull everyone's estimates off.
func (s *Store) CreateReceiver(id, name string) error {
	if name == "" {
		name = id
	}
	_, err := s.DB.Exec(`INSERT INTO receivers(id,name,sim,enabled,first_seen,last_seen,source) VALUES(?,?,0,0,?,0,'')`, id, name, now())
	return err
}

// RestoreReceiver brings back a live receiver that was removed with its data
// kept. It reports false when there is no such removed receiver.
func (s *Store) RestoreReceiver(id, name string) (bool, error) {
	if name == "" {
		name = id
	}
	res, err := s.DB.Exec(`UPDATE receivers SET removed=0, name=? WHERE id=? AND sim=0 AND removed=1`, name, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// Removal says what RemoveReceiver took away.
type Removal struct {
	Arrivals int64 `json:"arrivals"` // timed packets deleted
	Events   int64 `json:"events"`   // transmissions left with no arrivals, deleted
	Updated  int64 `json:"updated"`  // transmissions that lost this receiver's arrival
}

// RemoveReceiver takes a live receiver out of the console; its broker login
// goes at once. With purge false the row stays, marked removed, so what it
// timed keeps counting with its position and offset. With purge true the
// receiver, its history and every arrival it recorded are deleted; the
// transmissions it was part of lose its time (and their fixes), those it alone
// heard go, and the nodes involved are recounted. sql.ErrNoRows when there is
// no such live receiver.
func (s *Store) RemoveReceiver(id string, purge bool) (Removal, error) {
	var out Removal
	tx, err := s.DB.Begin()
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	var one int
	if err := tx.QueryRow(`SELECT 1 FROM receivers WHERE id=? AND sim=0`, id).Scan(&one); err != nil {
		return out, err
	}
	if !purge {
		if _, err := tx.Exec(`UPDATE receivers SET removed=1, mqtt_hash=NULL, mqtt_set=0 WHERE id=?`, id); err != nil {
			return out, err
		}
		return out, tx.Commit()
	}
	var nodes []string
	rows, err := tx.Query(`SELECT DISTINCT e.node FROM events e JOIN arrivals a ON a.event_id=e.id
	  WHERE a.receiver=? AND e.node IS NOT NULL AND e.sim=0`, id)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var n string
		if rows.Scan(&n) == nil {
			nodes = append(nodes, n)
		}
	}
	rows.Close()
	res, err := tx.Exec(`UPDATE events SET
	    n_rx=(SELECT COUNT(*) FROM arrivals a WHERE a.event_id=events.id AND a.receiver<>?),
	    t_ns=COALESCE((SELECT MIN(a.t_ns) FROM arrivals a WHERE a.event_id=events.id AND a.receiver<>?), t_ns),
	    fix_lat=NULL, fix_lon=NULL, fix_rms_ns=NULL
	  WHERE sim=0 AND id IN (SELECT event_id FROM arrivals WHERE receiver=?)`, id, id, id)
	if err != nil {
		return out, err
	}
	out.Updated, _ = res.RowsAffected()
	if res, err = tx.Exec(`DELETE FROM arrivals WHERE receiver=?`, id); err != nil {
		return out, err
	}
	out.Arrivals, _ = res.RowsAffected()
	if res, err = tx.Exec(`DELETE FROM events WHERE n_rx=0 AND sim=0`); err != nil { // raws go with them
		return out, err
	}
	out.Events, _ = res.RowsAffected()
	out.Updated -= out.Events
	for _, n := range nodes {
		if _, err := tx.Exec(`UPDATE nodes SET events=(SELECT COUNT(*) FROM events WHERE node=nodes.key),
		    multi=(SELECT COUNT(*) FROM events WHERE node=nodes.key AND n_rx>=2), est_at=0 WHERE key=?`, n); err != nil {
			return out, err
		}
		// Nothing left to estimate from: drop the old estimate rather than keep it.
		if _, err := tx.Exec(`UPDATE nodes SET est_lat=NULL,est_lon=NULL,est_radius_m=NULL,est_mass=NULL,est_events=0,est_rx=0
		    WHERE key=? AND multi=0`, n); err != nil {
			return out, err
		}
	}
	for _, q := range []string{`DELETE FROM rx_hist WHERE receiver=?`, `DELETE FROM rx_places WHERE receiver=?`, `DELETE FROM receivers WHERE id=?`} {
		if _, err := tx.Exec(q, id); err != nil {
			return out, err
		}
	}
	return out, tx.Commit()
}

// SetReceiverLogin stores the hash of a newly issued broker password (nil
// removes the login). It reports false when there is no such live receiver.
func (s *Store) SetReceiverLogin(id string, hash []byte) (bool, error) {
	var res sql.Result
	var err error
	if hash == nil {
		res, err = s.DB.Exec(`UPDATE receivers SET mqtt_hash=NULL, mqtt_set=0 WHERE id=? AND sim=0`, id)
	} else {
		res, err = s.DB.Exec(`UPDATE receivers SET mqtt_hash=?, mqtt_set=? WHERE id=? AND sim=0`, hash, now(), id)
	}
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ReceiverLoginHash returns a live receiver's broker password hash, if it has one.
func (s *Store) ReceiverLoginHash(id string) ([]byte, bool) {
	var h []byte
	if err := s.DB.QueryRow(`SELECT mqtt_hash FROM receivers WHERE id=? AND sim=0 AND mqtt_hash IS NOT NULL`, id).Scan(&h); err != nil {
		return nil, false
	}
	return h, len(h) > 0
}

// TouchReceiverAuth records that the broker accepted a receiver's login.
func (s *Store) TouchReceiverAuth(id string) {
	s.DB.Exec(`UPDATE receivers SET mqtt_at=? WHERE id=?`, now(), id)
}

// TouchReceiver records that a receiver was heard from. A live receiver first
// heard here (not added in the console) starts switched off, as in
// CreateReceiver; simulated ones start on.
func (s *Store) TouchReceiver(id, source string, sim bool) error {
	t := now()
	_, err := s.DB.Exec(`INSERT INTO receivers(id,name,sim,enabled,first_seen,last_seen,source) VALUES(?,?,?,?,?,?,?)
	  ON CONFLICT(id) DO UPDATE SET last_seen=excluded.last_seen, source=excluded.source`, id, id, sim, sim, t, t, source)
	return err
}

// ReceiverStatus is what a receiver says about itself every 30 s.
type ReceiverStatus struct {
	HW, FW        string
	Locked        bool
	Sats          int
	Lat, Lon, Alt float64
	HasPos        bool
	ClockPPM      *float64
	TempC         *float64
	JSON          string
}

func (s *Store) UpdateReceiverStatus(id, source string, sim bool, st ReceiverStatus) error {
	if err := s.TouchReceiver(id, source, sim); err != nil {
		return err
	}
	_, err := s.DB.Exec(`UPDATE receivers SET last_status=?, status=?, hw=?, fw=?, locked=?, sats=?, clock_ppm=COALESCE(?,clock_ppm),
	  lat=CASE WHEN pos_fixed=0 AND ? THEN ? ELSE lat END,
	  lon=CASE WHEN pos_fixed=0 AND ? THEN ? ELSE lon END,
	  alt=CASE WHEN pos_fixed=0 AND ? THEN ? ELSE alt END
	  WHERE id=?`, now(), st.JSON, st.HW, st.FW, st.Locked, st.Sats, st.ClockPPM,
		st.HasPos, st.Lat, st.HasPos, st.Lon, st.HasPos, st.Alt, id)
	if err != nil {
		return err
	}
	_, err = s.DB.Exec(`INSERT OR REPLACE INTO rx_hist(receiver,t,ppm,tc,sats,locked) VALUES(?,?,?,?,?,?)`,
		id, now(), st.ClockPPM, st.TempC, st.Sats, st.Locked)
	if err == nil && st.HasPos {
		err = s.trackPlace(id, st)
	}
	return err
}

// HistPoint is one time bucket of a receiver's status history.
type HistPoint struct {
	T      int64    `json:"t"`
	PPM    *float64 `json:"ppm"`
	PPMMin *float64 `json:"ppmMin"`
	PPMMax *float64 `json:"ppmMax"`
	TC     *float64 `json:"tc"`
	Sats   int      `json:"sats"`   // fewest in the bucket
	Locked float64  `json:"locked"` // share of reports with GPS lock
	N      int      `json:"n"`
}

// RxHistory returns a receiver's status history since a time, averaged
// into buckets of the given length (seconds).
func (s *Store) RxHistory(ctx context.Context, id string, since, bucket int64) ([]HistPoint, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT (t/?)*?, AVG(ppm), MIN(ppm), MAX(ppm), AVG(tc), MIN(sats), AVG(locked), COUNT(*)
	  FROM rx_hist WHERE receiver=? AND t>=? GROUP BY 1 ORDER BY 1`, bucket, bucket, id, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []HistPoint{}
	for rows.Next() {
		var p HistPoint
		if err := rows.Scan(&p.T, &p.PPM, &p.PPMMin, &p.PPMMax, &p.TC, &p.Sats, &p.Locked, &p.N); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ReceiverEdit is what an admin may change.
type ReceiverEdit struct {
	Name     *string  `json:"name"`
	Enabled  *bool    `json:"enabled"`
	OffsetNs *float64 `json:"offsetNs"`
	PosFixed *bool    `json:"posFixed"`
	Lat      *float64 `json:"lat"`
	Lon      *float64 `json:"lon"`
}

func (s *Store) EditReceiver(id string, e ReceiverEdit) error {
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var exists int
	if err := tx.QueryRow(`SELECT 1 FROM receivers WHERE id=?`, id).Scan(&exists); err != nil {
		return err
	}
	if e.Name != nil {
		tx.Exec(`UPDATE receivers SET name=? WHERE id=?`, *e.Name, id)
	}
	if e.Enabled != nil {
		tx.Exec(`UPDATE receivers SET enabled=? WHERE id=?`, *e.Enabled, id)
	}
	if e.OffsetNs != nil {
		// Same value again (an older console sent it with every save): not a hand-set offset.
		tx.Exec(`UPDATE receivers SET offset_ns=?, cal_at=?, cal_src='manual', cal_n=0, cal_mad=0 WHERE id=? AND offset_ns<>?`, *e.OffsetNs, now(), id, *e.OffsetNs)
	}
	if e.PosFixed != nil {
		tx.Exec(`UPDATE receivers SET pos_fixed=? WHERE id=?`, *e.PosFixed, id)
	}
	if e.Lat != nil && e.Lon != nil {
		tx.Exec(`UPDATE receivers SET lat=?, lon=? WHERE id=?`, *e.Lat, *e.Lon, id)
		// A correction of where it is now, not a move: earlier places stay as they were.
		tx.Exec(`INSERT OR IGNORE INTO rx_places(receiver,since,lat,lon,alat,alon) VALUES(?,0,?,?,?,?)`, id, *e.Lat, *e.Lon, *e.Lat, *e.Lon)
		tx.Exec(`UPDATE rx_places SET lat=?, lon=?, alat=?, alon=? WHERE receiver=? AND since=(SELECT MAX(since) FROM rx_places WHERE receiver=?)`,
			*e.Lat, *e.Lon, *e.Lat, *e.Lon, id, id)
	}
	return tx.Commit()
}

// ---------- adverts / directory ----------

func (s *Store) RecordAdvert(pubkey, name, role string, hasLoc bool, lat, lon float64, t int64, sim bool) error {
	var la, lo any
	if hasLoc {
		la, lo = lat, lon
	}
	_, err := s.DB.Exec(`INSERT INTO directory(pubkey,name,role,adv_lat,adv_lon,last_advert,sim) VALUES(?,?,?,?,?,?,?)
	  ON CONFLICT(pubkey) DO UPDATE SET name=CASE WHEN excluded.name<>'' THEN excluded.name ELSE name END,
	    role=excluded.role, adv_lat=excluded.adv_lat, adv_lon=excluded.adv_lon, last_advert=MAX(last_advert, excluded.last_advert)`,
		pubkey, name, role, la, lo, t, sim)
	return err
}

// ResolvePrefix returns the single advertised key starting with prefix, or "".
func (s *Store) ResolvePrefix(prefix string) string {
	rows, err := s.DB.Query(`SELECT pubkey FROM directory WHERE pubkey >= ? AND pubkey < ? LIMIT 2`, prefix, prefix+"G")
	if err != nil {
		return ""
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var k string
		rows.Scan(&k)
		keys = append(keys, k)
	}
	if len(keys) == 1 {
		return keys[0]
	}
	return ""
}

// ---------- events ----------

type Arrival struct {
	Receiver string
	TNs      int64
	HNs      *int64
	Per      int64
	FE, SNR  float64
	RSSI, TC float64
}

type NewEvent struct {
	TNs         int64
	Node        string
	IDBytes     int
	Prefix      string
	PayloadType int
	Route       int
	Len         int
	Sim         bool
	Raw         []byte
	Arrivals    []Arrival
}

// SaveEvent writes one transmission and its arrivals, and counts it on its node.
func (s *Store) SaveEvent(ev NewEvent) (int64, error) {
	tx, err := s.DB.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var node any
	if ev.Node != "" {
		node = ev.Node
	}
	res, err := tx.Exec(`INSERT INTO events(t_ns,node,id_bytes,payload_type,route,n_rx,len,sim) VALUES(?,?,?,?,?,?,?,?)`,
		ev.TNs, node, ev.IDBytes, ev.PayloadType, ev.Route, len(ev.Arrivals), ev.Len, ev.Sim)
	if err != nil {
		return 0, err
	}
	id, _ := res.LastInsertId()
	for _, a := range ev.Arrivals {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO arrivals(event_id,receiver,t_ns,h_ns,per,fe,snr,rssi,tc) VALUES(?,?,?,?,?,?,?,?,?)`,
			id, a.Receiver, a.TNs, a.HNs, a.Per, a.FE, a.SNR, a.RSSI, a.TC); err != nil {
			return 0, err
		}
	}
	if len(ev.Arrivals) >= 2 {
		if _, err := tx.Exec(`INSERT INTO raws(event_id,raw) VALUES(?,?)`, id, ev.Raw); err != nil {
			return 0, err
		}
	}
	if ev.Node != "" {
		t := ev.TNs / 1e9
		multi := 0
		if len(ev.Arrivals) >= 2 {
			multi = 1
		}
		if _, err := tx.Exec(`INSERT INTO nodes(key,prefix,id_bytes,first_seen,last_seen,events,multi,sim) VALUES(?,?,?,?,?,1,?,?)
		  ON CONFLICT(key) DO UPDATE SET last_seen=MAX(last_seen,excluded.last_seen), events=events+1, multi=multi+excluded.multi,
		    id_bytes=MAX(id_bytes,excluded.id_bytes)`, ev.Node, ev.Prefix, ev.IDBytes, t, t, multi, ev.Sim); err != nil {
			return 0, err
		}
	}
	return id, tx.Commit()
}

func (s *Store) SetEventFix(id int64, lat, lon, rms float64) error {
	_, err := s.DB.Exec(`UPDATE events SET fix_lat=?, fix_lon=?, fix_rms_ns=? WHERE id=?`, lat, lon, rms, id)
	return err
}

// SolverObs is one arrival joined with where its receiver was at the time.
type SolverObs struct {
	EventID  int64
	Node     string
	Receiver string
	TNs      int64
	OffsetNs float64
	// Calibrated is false until the receiver's offset has been worked out
	// or set; its times then carry an unknown fixed delay.
	Calibrated bool
	Lat, Lon   float64
	Alt        float64
}

// EventObservations returns arrivals at enabled, positioned receivers for
// multi-receiver events matching the filter, newest events first.
func (s *Store) EventObservations(ctx context.Context, node string, eventID int64, sinceNs int64, limit int, sim bool) ([]SolverObs, error) {
	q := `SELECT id, node FROM events WHERE n_rx>=2 AND t_ns>=? AND sim=? %s ORDER BY t_ns DESC LIMIT ?`
	args := []any{sinceNs, sim}
	filter := ""
	if node != "" {
		filter = "AND node=?"
		args = append(args, node)
	}
	if eventID != 0 {
		filter += " AND id=?"
		args = append(args, eventID)
	}
	args = append(args, limit)
	return s.observations(ctx, fmt.Sprintf(q, filter), args...)
}

// observations returns the arrivals of the events (id, node) a query picks,
// each with where its receiver was at the time.
func (s *Store) observations(ctx context.Context, events string, args ...any) ([]SolverObs, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT a.event_id, COALESCE(e.node,''), a.receiver, a.t_ns, r.offset_ns, r.cal_at>0, `+placeCols+`
	  FROM (`+events+`) e
	  JOIN arrivals a ON a.event_id=e.id
	  JOIN receivers r ON r.id=a.receiver AND r.enabled=1 AND r.lat IS NOT NULL AND r.lon IS NOT NULL`+placeJoin+`
	  ORDER BY a.event_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SolverObs
	for rows.Next() {
		var o SolverObs
		if err := rows.Scan(&o.EventID, &o.Node, &o.Receiver, &o.TNs, &o.OffsetNs, &o.Calibrated, &o.Lat, &o.Lon, &o.Alt); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// ---------- nodes ----------

type Node struct {
	Key        string   `json:"key"`
	Prefix     string   `json:"prefix"`
	IDBytes    int      `json:"idBytes"`
	PubKey     string   `json:"pubkey,omitempty"`
	Name       string   `json:"name"`
	Role       string   `json:"role"`
	AdvLat     *float64 `json:"advLat,omitempty"`
	AdvLon     *float64 `json:"advLon,omitempty"`
	FirstSeen  int64    `json:"firstSeen"`
	LastSeen   int64    `json:"lastSeen"`
	Events     int      `json:"events"`
	Multi      int      `json:"multi"`
	Sim        bool     `json:"sim"`
	Reference  bool     `json:"reference"`
	RefLat     *float64 `json:"refLat,omitempty"`
	RefLon     *float64 `json:"refLon,omitempty"`
	EstLat     *float64 `json:"estLat,omitempty"`
	EstLon     *float64 `json:"estLon,omitempty"`
	EstRadiusM *float64 `json:"estRadiusM,omitempty"`
	EstMass    *float64 `json:"estMass,omitempty"`
	EstEvents  int      `json:"estEvents"`
	EstRx      int      `json:"estRx"`
	EstAt      int64    `json:"estAt"`
	Note       string   `json:"note"`
}

const nodeSel = `SELECT n.key,n.prefix,n.id_bytes,COALESCE(d.pubkey,''),COALESCE(d.name,''),COALESCE(d.role,''),d.adv_lat,d.adv_lon,
  n.first_seen,n.last_seen,n.events,n.multi,n.sim,n.reference,n.ref_lat,n.ref_lon,n.est_lat,n.est_lon,n.est_radius_m,n.est_mass,
  n.est_events,n.est_rx,n.est_at,n.note
  FROM nodes n LEFT JOIN directory d ON n.key = 'pk:' || d.pubkey`

func scanNode(sc interface{ Scan(...any) error }) (Node, error) {
	var n Node
	err := sc.Scan(&n.Key, &n.Prefix, &n.IDBytes, &n.PubKey, &n.Name, &n.Role, &n.AdvLat, &n.AdvLon, &n.FirstSeen, &n.LastSeen,
		&n.Events, &n.Multi, &n.Sim, &n.Reference, &n.RefLat, &n.RefLon, &n.EstLat, &n.EstLon, &n.EstRadiusM, &n.EstMass,
		&n.EstEvents, &n.EstRx, &n.EstAt, &n.Note)
	return n, err
}

func (s *Store) Nodes(ctx context.Context, sim bool) ([]Node, error) {
	rows, err := s.DB.QueryContext(ctx, nodeSel+` WHERE n.sim=? ORDER BY n.multi DESC, n.events DESC LIMIT 2000`, sim)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Node
	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func (s *Store) Node(ctx context.Context, key string) (Node, error) {
	return scanNode(s.DB.QueryRowContext(ctx, nodeSel+` WHERE n.key=?`, key))
}

// NodesToEstimate are nodes with multi-receiver events newer than their estimate.
func (s *Store) NodesToEstimate(ctx context.Context) ([]string, error) {
	// At most once every two minutes per node; InvalidateEstimates (est_at=0) forces it.
	rows, err := s.DB.QueryContext(ctx, `SELECT key FROM nodes WHERE multi>0 AND last_seen>est_at AND est_at<? ORDER BY last_seen DESC LIMIT 200`, now()-120)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var k string
		rows.Scan(&k)
		out = append(out, k)
	}
	return out, rows.Err()
}

// SetEstimate stores a node's estimate; sites is how many separate places heard it.
func (s *Store) SetEstimate(key string, lat, lon, radius, mass float64, events, sites int) error {
	_, err := s.DB.Exec(`UPDATE nodes SET est_lat=?,est_lon=?,est_radius_m=?,est_mass=?,est_events=?,est_rx=?,est_at=? WHERE key=?`,
		lat, lon, radius, mass, events, sites, now(), key)
	return err
}

// ClearEstimate marks a node as looked at with nothing usable.
func (s *Store) ClearEstimate(key string) error {
	_, err := s.DB.Exec(`UPDATE nodes SET est_lat=NULL,est_lon=NULL,est_radius_m=NULL,est_mass=NULL,est_events=0,est_rx=0,est_at=? WHERE key=?`, now(), key)
	return err
}

// InvalidateEstimates forces every node to be recomputed (after calibration or a receiver edit).
// InvalidateSim marks one side's (live or sim) estimates and fixes stale.
func (s *Store) InvalidateSim(sim bool) {
	s.DB.Exec(`UPDATE nodes SET est_at=0 WHERE sim=?`, sim)
	s.DB.Exec(`UPDATE events SET fix_lat=NULL, fix_lon=NULL, fix_rms_ns=NULL WHERE n_rx>=3 AND sim=?`, sim)
}

func (s *Store) InvalidateEstimates() error {
	_, err := s.DB.Exec(`UPDATE nodes SET est_at=0`)
	return err
}

func (s *Store) SetReference(key string, on bool, lat, lon *float64, note string) error {
	if on && (lat == nil || lon == nil) {
		return errors.New("a reference needs a position")
	}
	res, err := s.DB.Exec(`UPDATE nodes SET reference=?, ref_lat=?, ref_lon=?, note=? WHERE key=?`, on, lat, lon, note, key)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// PreReference marks a live node as a reference by its full public key,
// creating its row if no receiver has heard it yet (events 0, never heard),
// so its arrivals count for calibration from the first one. If the console
// has not seen its advert, name and position go into the directory too, so
// 2-3 byte prefixes resolve to it; a later real advert overwrites them.
func (s *Store) PreReference(pubkey, name string, lat, lon float64, note string) (created bool, err error) {
	tx, err := s.DB.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`INSERT INTO nodes(key,prefix,id_bytes,first_seen,last_seen,sim) VALUES(?,?,32,0,0,0) ON CONFLICT(key) DO NOTHING`,
		"pk:"+pubkey, pubkey[:6])
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	if _, err = tx.Exec(`UPDATE nodes SET reference=1, ref_lat=?, ref_lon=?, note=?, est_at=0 WHERE key=?`, lat, lon, note, "pk:"+pubkey); err != nil {
		return false, err
	}
	if name != "" {
		if _, err = tx.Exec(`INSERT INTO directory(pubkey,name,role,adv_lat,adv_lon,last_advert,sim) VALUES(?,?,'repeater',?,?,0,0)
		  ON CONFLICT DO NOTHING`, pubkey, name, lat, lon); err != nil {
			return false, err
		}
	}
	return n > 0, tx.Commit()
}

// References lists reference nodes on one side (live or sim).
func (s *Store) References(ctx context.Context, sim bool) ([]Node, error) {
	rows, err := s.DB.QueryContext(ctx, nodeSel+` WHERE n.sim=? AND n.reference=1 ORDER BY d.name`, sim)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Node
	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// ReferenceObservations returns arrivals of events sent by reference nodes.
func (s *Store) ReferenceObservations(ctx context.Context, sinceNs int64, sim bool) ([]SolverObs, map[string][2]float64, error) {
	refs := map[string][2]float64{}
	rows, err := s.DB.QueryContext(ctx, `SELECT key, ref_lat, ref_lon FROM nodes WHERE reference=1 AND sim=?`, sim)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var k string
		var la, lo float64
		rows.Scan(&k, &la, &lo)
		refs[k] = [2]float64{la, lo}
	}
	rows.Close()
	if len(refs) == 0 {
		return nil, refs, nil
	}
	rows, err = s.DB.QueryContext(ctx, `SELECT a.event_id, e.node, a.receiver, a.t_ns, `+placeCols+`
	  FROM events e JOIN nodes n ON n.key=e.node AND n.reference=1
	  JOIN arrivals a ON a.event_id=e.id
	  JOIN receivers r ON r.id=a.receiver AND r.lat IS NOT NULL AND r.enabled=1`+placeJoin+`
	  WHERE e.n_rx>=2 AND e.t_ns>=? AND e.sim=? ORDER BY a.event_id LIMIT 200000`, sinceNs, sim)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var out []SolverObs
	for rows.Next() {
		var o SolverObs
		if err := rows.Scan(&o.EventID, &o.Node, &o.Receiver, &o.TNs, &o.Lat, &o.Lon, &o.Alt); err != nil {
			return nil, nil, err
		}
		out = append(out, o)
	}
	return out, refs, rows.Err()
}

// ---------- event listing ----------

type EventRow struct {
	ID          int64          `json:"id"`
	TNs         int64          `json:"tNs"`
	Node        string         `json:"node"`
	Name        string         `json:"name"`
	IDBytes     int            `json:"idBytes"`
	PayloadType int            `json:"payloadType"`
	Route       int            `json:"route"`
	NRx         int            `json:"nRx"`
	Len         int            `json:"len"`
	FixLat      *float64       `json:"fixLat,omitempty"`
	FixLon      *float64       `json:"fixLon,omitempty"`
	FixRmsNs    *float64       `json:"fixRmsNs,omitempty"`
	Arrivals    []ArrivalShort `json:"arrivals"`
}

type ArrivalShort struct {
	Receiver string  `json:"rx"`
	RelNs    int64   `json:"relNs"`
	FE       float64 `json:"fe"`
	SNR      float64 `json:"snr"`
}

func (s *Store) Events(ctx context.Context, node string, minRx, limit int, sim bool) ([]EventRow, error) {
	q := `SELECT e.id,e.t_ns,COALESCE(e.node,''),COALESCE(d.name,''),e.id_bytes,e.payload_type,e.route,e.n_rx,e.len,e.fix_lat,e.fix_lon,e.fix_rms_ns
	  FROM events e LEFT JOIN directory d ON e.node = 'pk:' || d.pubkey WHERE e.n_rx>=? AND e.sim=?`
	args := []any{minRx, sim}
	if node != "" {
		q += ` AND e.node=?`
		args = append(args, node)
	}
	q += ` ORDER BY e.t_ns DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	var out []EventRow
	idx := map[int64]int{}
	for rows.Next() {
		var e EventRow
		if err := rows.Scan(&e.ID, &e.TNs, &e.Node, &e.Name, &e.IDBytes, &e.PayloadType, &e.Route, &e.NRx, &e.Len, &e.FixLat, &e.FixLon, &e.FixRmsNs); err != nil {
			rows.Close()
			return nil, err
		}
		idx[e.ID] = len(out)
		out = append(out, e)
	}
	rows.Close()
	if len(out) == 0 {
		return out, nil
	}
	ids := make([]string, 0, len(out))
	for _, e := range out {
		ids = append(ids, strconv.FormatInt(e.ID, 10))
	}
	ar, err := s.DB.QueryContext(ctx, `SELECT event_id, receiver, t_ns, fe, snr FROM arrivals WHERE event_id IN (`+strings.Join(ids, ",")+`) ORDER BY t_ns`)
	if err != nil {
		return nil, err
	}
	defer ar.Close()
	for ar.Next() {
		var id, t int64
		var a ArrivalShort
		ar.Scan(&id, &a.Receiver, &t, &a.FE, &a.SNR)
		e := &out[idx[id]]
		a.RelNs = t - e.TNs
		e.Arrivals = append(e.Arrivals, a)
	}
	return out, ar.Err()
}

// ---------- summary ----------

type Summary struct {
	Receivers      int      `json:"receivers"`
	ReceiversLive  int      `json:"receiversLive"`
	ReceiversLock  int      `json:"receiversLocked"`
	Events24h      int      `json:"events24h"`
	Multi24h       int      `json:"multi24h"`
	Three24h       int      `json:"three24h"`
	Nodes          int      `json:"nodes"`
	Located        int      `json:"located"`
	Hourly         [][3]int `json:"hourly"` // [hours ago, events, multi]
	DirectoryNodes int      `json:"directoryNodes"`
}

func (s *Store) Summary(ctx context.Context, sim bool) (Summary, error) {
	var sm Summary
	t := now()
	s.DB.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(last_seen>?),0), COALESCE(SUM(locked=1 AND last_status>?),0) FROM receivers WHERE sim=?`,
		t-120, t-120, sim).Scan(&sm.Receivers, &sm.ReceiversLive, &sm.ReceiversLock)
	since := (t - 86400) * 1e9
	s.DB.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(n_rx>=2),0), COALESCE(SUM(n_rx>=3),0) FROM events WHERE t_ns>=? AND sim=?`, since, sim).
		Scan(&sm.Events24h, &sm.Multi24h, &sm.Three24h)
	s.DB.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(est_lat IS NOT NULL),0) FROM nodes WHERE sim=?`, sim).Scan(&sm.Nodes, &sm.Located)
	s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM directory WHERE sim=?`, sim).Scan(&sm.DirectoryNodes)
	rows, err := s.DB.QueryContext(ctx, `SELECT (? - t_ns/1000000000)/3600 AS h, COUNT(*), SUM(n_rx>=2) FROM events WHERE t_ns>=? AND sim=? GROUP BY h ORDER BY h`, t, since, sim)
	if err != nil {
		return sm, err
	}
	defer rows.Close()
	for rows.Next() {
		var h [3]int
		rows.Scan(&h[0], &h[1], &h[2])
		sm.Hourly = append(sm.Hourly, h)
	}
	return sm, rows.Err()
}

// RxActivity counts each receiver's arrivals in the last 24 h.
func (s *Store) RxActivity(ctx context.Context) (map[string][2]int, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT a.receiver, COUNT(*), SUM(e.n_rx>=2) FROM arrivals a JOIN events e ON e.id=a.event_id WHERE a.t_ns>=? GROUP BY a.receiver`,
		(now()-86400)*1e9)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][2]int{}
	for rows.Next() {
		var id string
		var c [2]int
		rows.Scan(&id, &c[0], &c[1])
		out[id] = c
	}
	return out, rows.Err()
}

// ---------- housekeeping ----------

// Prune drops single-receiver events after keepSingle days and everything
// after keepAll days. Raw packet bytes go with their events.
func (s *Store) Prune(keepSingleDays, keepAllDays int) error {
	t := now()
	if _, err := s.DB.Exec(`DELETE FROM events WHERE n_rx<2 AND t_ns<?`, (t-int64(keepSingleDays)*86400)*1e9); err != nil {
		return err
	}
	if _, err := s.DB.Exec(`DELETE FROM events WHERE t_ns<?`, (t-int64(keepAllDays)*86400)*1e9); err != nil {
		return err
	}
	// Simulated traffic is only for looking at: two days is plenty.
	if _, err := s.DB.Exec(`DELETE FROM events WHERE sim=1 AND t_ns<?`, (t-2*86400)*1e9); err != nil {
		return err
	}
	s.prunePlaces(t - int64(keepAllDays)*86400)
	// Clock and temperature history: 30 days, simulated receivers 2.
	s.DB.Exec(`DELETE FROM rx_hist WHERE t<?`, t-30*86400)
	s.DB.Exec(`DELETE FROM rx_hist WHERE t<? AND receiver IN (SELECT id FROM receivers WHERE sim=1)`, t-2*86400)
	_, err := s.DB.Exec(`DELETE FROM audit WHERE t<?`, t-400*86400)
	return err
}

// PurgeSim deletes every simulated row.
func (s *Store) PurgeSim() error {
	for _, q := range []string{`DELETE FROM rx_hist WHERE receiver IN (SELECT id FROM receivers WHERE sim=1)`,
		`DELETE FROM rx_places WHERE receiver IN (SELECT id FROM receivers WHERE sim=1)`, `DELETE FROM events WHERE sim=1`, `DELETE FROM nodes WHERE sim=1`, `DELETE FROM directory WHERE sim=1`, `DELETE FROM receivers WHERE sim=1`} {
		if _, err := s.DB.Exec(q); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) HasSim() bool {
	var n int
	s.DB.QueryRow(`SELECT COUNT(*) FROM receivers WHERE sim=1`).Scan(&n)
	return n > 0
}

// AddArrival attaches a late receiver to an event already saved. It returns
// false if that receiver was already on the event.
func (s *Store) AddArrival(eventID int64, a Arrival, raw []byte) (bool, error) {
	tx, err := s.DB.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`INSERT OR IGNORE INTO arrivals(event_id,receiver,t_ns,h_ns,per,fe,snr,rssi,tc) VALUES(?,?,?,?,?,?,?,?,?)`,
		eventID, a.Receiver, a.TNs, a.HNs, a.Per, a.FE, a.SNR, a.RSSI, a.TC)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false, nil
	}
	var nrx int
	var node sql.NullString
	if err := tx.QueryRow(`UPDATE events SET n_rx=n_rx+1, t_ns=MIN(t_ns,?), fix_lat=NULL, fix_lon=NULL, fix_rms_ns=NULL WHERE id=? RETURNING n_rx, node`, a.TNs, eventID).Scan(&nrx, &node); err != nil {
		return false, err
	}
	if nrx == 2 {
		tx.Exec(`INSERT OR IGNORE INTO raws(event_id,raw) VALUES(?,?)`, eventID, raw)
		if node.Valid {
			tx.Exec(`UPDATE nodes SET multi=multi+1 WHERE key=?`, node.String)
		}
	}
	if node.Valid {
		tx.Exec(`UPDATE nodes SET est_at=0 WHERE key=?`, node.String)
	}
	return true, tx.Commit()
}

// EventsWithoutFix are 3+ receiver events not yet given a point fix.
func (s *Store) EventsWithoutFix(ctx context.Context, sinceNs int64) ([]int64, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id FROM events WHERE n_rx>=3 AND fix_lat IS NULL AND fix_rms_ns IS NULL AND t_ns>=? ORDER BY t_ns DESC LIMIT 500`, sinceNs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		rows.Scan(&id)
		out = append(out, id)
	}
	return out, rows.Err()
}

// MarkNoFix records that an event could not be fixed (too few positioned receivers).
func (s *Store) MarkNoFix(id int64) {
	s.DB.Exec(`UPDATE events SET fix_rms_ns=-1 WHERE id=?`, id)
}

// EventSim tells whether an event is simulated.
func (s *Store) EventSim(id int64) (bool, error) {
	var sim bool
	err := s.DB.QueryRow(`SELECT sim FROM events WHERE id=?`, id).Scan(&sim)
	return sim, err
}

// Audit appends to the audit log.
func (s *Store) Audit(user, ip, action, detail string) {
	if len(detail) > 500 {
		detail = detail[:500]
	}
	s.DB.Exec(`INSERT INTO audit(t,user,ip,action,detail) VALUES(?,?,?,?,?)`, now(), user, ip, action, detail)
}

type AuditRow struct {
	T      int64  `json:"t"`
	User   string `json:"user"`
	IP     string `json:"ip"`
	Action string `json:"action"`
	Detail string `json:"detail"`
}

func (s *Store) AuditLog(limit int) ([]AuditRow, error) {
	rows, err := s.DB.Query(`SELECT t,user,ip,action,detail FROM audit ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditRow
	for rows.Next() {
		var a AuditRow
		rows.Scan(&a.T, &a.User, &a.IP, &a.Action, &a.Detail)
		out = append(out, a)
	}
	return out, rows.Err()
}

// MergePrefixNodes folds nodes known only by a 2-3 byte prefix into the full
// key once an advert shows which node that prefix is, provided exactly one
// advertised key has that prefix. It returns how many were merged.
func (s *Store) MergePrefixNodes(pubkey string, sim bool) int {
	rows, err := s.DB.Query(`SELECT key, prefix FROM nodes WHERE key LIKE 'pfx:%' AND id_bytes>=2 AND sim=?`, sim)
	if err != nil {
		return 0
	}
	var cands []string
	for rows.Next() {
		var k, p string
		rows.Scan(&k, &p)
		if len(p) >= 4 && strings.HasPrefix(pubkey, p) {
			cands = append(cands, k)
		}
	}
	rows.Close()
	merged := 0
	pk := "pk:" + pubkey
	for _, k := range cands {
		if s.ResolvePrefix(strings.TrimPrefix(k, "pfx:")) != pubkey {
			continue
		}
		tx, err := s.DB.Begin()
		if err != nil {
			return merged
		}
		var first, last int64
		var evs, multi, idb int
		if tx.QueryRow(`SELECT first_seen,last_seen,events,multi,id_bytes FROM nodes WHERE key=?`, k).Scan(&first, &last, &evs, &multi, &idb) != nil {
			tx.Rollback()
			continue
		}
		tx.Exec(`UPDATE events SET node=? WHERE node=?`, pk, k)
		tx.Exec(`INSERT INTO nodes(key,prefix,id_bytes,first_seen,last_seen,events,multi,sim) VALUES(?,?,?,?,?,?,?,?)
		  ON CONFLICT(key) DO UPDATE SET first_seen=MIN(first_seen,excluded.first_seen), last_seen=MAX(last_seen,excluded.last_seen),
		    events=events+excluded.events, multi=multi+excluded.multi, est_at=0`, pk, pubkey[:6], 32, first, last, evs, multi, sim)
		tx.Exec(`DELETE FROM nodes WHERE key=?`, k)
		if tx.Commit() == nil {
			merged++
		}
	}
	return merged
}
