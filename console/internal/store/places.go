package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"tdoaweb/internal/geo"
)

// Receivers move. rx_places keeps where each one was and from when, so a
// packet is always solved from the place it was heard at, however far the
// receiver has gone since. A receiver's first place starts at 0 (it covers
// everything before the first move); a place lasts until the next one starts.

// MoveM is how far a GPS position must be from where the receiver settled
// before it counts as a move rather than GPS wander. 200 m is under 1 µs.
const MoveM = 200

// StayS is how long a receiver must have been somewhere for that place to
// shape the map and get its own share of a node's packets. Shorter stops
// (driving between two sites) still place their own packets correctly.
const StayS = 600

// placeJoin gives p, the place receiver r was at when it heard arrival a.
const placeJoin = ` LEFT JOIN rx_places p ON p.receiver=a.receiver AND p.since=(SELECT MAX(q.since) FROM rx_places q
	    WHERE q.receiver=a.receiver AND q.since<=a.t_ns/1000000000)`

// placeCols are the coordinates to solve with.
const placeCols = `COALESCE(p.lat,r.lat), COALESCE(p.lon,r.lon), CASE WHEN p.lat IS NULL THEN COALESCE(r.alt,0) ELSE p.alt END`

// Place is somewhere a receiver was.
type Place struct {
	Receiver string
	Since    int64 // unix seconds; 0 = from the beginning
	Until    int64 // start of the next place; 0 = still there
	Lat, Lon float64
	Alt      float64
}

func (s *Store) migratePlaces() error {
	// lat/lon/alt follow the latest fix there; alat/alon are where it settled,
	// so slow drift cannot creep away unnoticed; seen is the last report from there.
	if _, err := s.DB.Exec(`CREATE TABLE IF NOT EXISTS rx_places(receiver TEXT NOT NULL, since INTEGER NOT NULL,
	  lat REAL NOT NULL, lon REAL NOT NULL, alt REAL NOT NULL DEFAULT 0, alat REAL NOT NULL, alon REAL NOT NULL,
	  seen INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(receiver, since)) WITHOUT ROWID`); err != nil {
		return err
	}
	// Receivers from before places were kept: all they did was at their current position.
	_, err := s.DB.Exec(`INSERT INTO rx_places(receiver,since,lat,lon,alt,alat,alon,seen)
	  SELECT id,0,lat,lon,COALESCE(alt,0),lat,lon,last_status FROM receivers
	  WHERE lat IS NOT NULL AND lon IS NOT NULL AND id NOT IN (SELECT receiver FROM rx_places)`)
	return err
}

// trackPlace files a GPS position under the receiver's current place, or
// starts a new place if it has moved.
func (s *Store) trackPlace(id string, st ReceiverStatus) error {
	t := now()
	var since, seen int64
	var alat, alon float64
	var pinned bool
	err := s.DB.QueryRow(`SELECT p.since,p.seen,p.alat,p.alon,r.pos_fixed FROM rx_places p JOIN receivers r ON r.id=p.receiver
	  WHERE p.receiver=? ORDER BY p.since DESC LIMIT 1`, id).Scan(&since, &seen, &alat, &alon, &pinned)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		_, err = s.DB.Exec(`INSERT INTO rx_places(receiver,since,lat,lon,alt,alat,alon,seen)
		  SELECT id,0,lat,lon,COALESCE(alt,0),lat,lon,? FROM receivers WHERE id=? AND lat IS NOT NULL AND lon IS NOT NULL`, t, id)
		return err
	case err != nil:
		return err
	case pinned:
		_, err = s.DB.Exec(`UPDATE rx_places SET seen=? WHERE receiver=? AND since=?`, t, id, since)
		return err
	}
	// The move happened after the last report from the old place and, if the
	// receiver was switched off for the trip, after it was switched on again.
	from := seen + 1
	var up struct {
		Up int64 `json:"up"`
	}
	if json.Unmarshal([]byte(st.JSON), &up) == nil && up.Up > 0 && up.Up < t {
		from = max(from, t-up.Up)
	}
	from = min(from, t)
	if geo.Distance(alat, alon, st.Lat, st.Lon) <= MoveM || from <= since {
		_, err = s.DB.Exec(`UPDATE rx_places SET lat=?,lon=?,alt=?,seen=? WHERE receiver=? AND since=?`, st.Lat, st.Lon, st.Alt, t, id, since)
		return err
	}
	_, err = s.DB.Exec(`INSERT INTO rx_places(receiver,since,lat,lon,alt,alat,alon,seen) VALUES(?,?,?,?,?,?,?,?)`,
		id, from, st.Lat, st.Lon, st.Alt, st.Lat, st.Lon, t)
	return err
}

// Places lists where a receiver has been, oldest first.
func (s *Store) Places(ctx context.Context, id string) ([]Place, error) {
	return s.places(ctx, `p.receiver=?`, id)
}

func (s *Store) places(ctx context.Context, where string, args ...any) ([]Place, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT * FROM (SELECT p.receiver, p.since,
	    COALESCE(LEAD(p.since) OVER (PARTITION BY p.receiver ORDER BY p.since),0) AS until, p.lat, p.lon, p.alt
	  FROM rx_places p JOIN receivers r ON r.id=p.receiver WHERE `+where+`) ORDER BY receiver, since`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Place
	for rows.Next() {
		var p Place
		if err := rows.Scan(&p.Receiver, &p.Since, &p.Until, &p.Lat, &p.Lon, &p.Alt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// maxPast caps how many earlier places shape the map and share a node's packets.
const maxPast = 8

// PastPlaces are the places enabled receivers have left but whose packets
// are still inside the solver's window, newest first. Brief stops are left out.
func (s *Store) PastPlaces(ctx context.Context, sinceNs int64, sim bool) ([]Place, error) {
	all, err := s.places(ctx, `r.enabled=1 AND r.sim=?`, sim)
	if err != nil {
		return nil, err
	}
	var out []Place
	for _, p := range all {
		if p.Until > sinceNs/1e9 && p.Until-p.Since >= StayS {
			out = append(out, p)
		}
	}
	// Newest first, so the cap drops the oldest.
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].Until > out[j-1].Until; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out[:min(len(out), maxPast)], nil
}

// NodeObservations returns up to limit of a node's multi-receiver events for
// locating it. Normally those are the newest. When a receiver has moved, each
// place it left gets an equal share: one busy evening back home must not push
// out what was heard from the other side of the node.
func (s *Store) NodeObservations(ctx context.Context, node string, sinceNs int64, limit int, sim bool) ([]SolverObs, error) {
	past, err := s.PastPlaces(ctx, sinceNs, sim)
	if err != nil {
		return nil, err
	}
	share := limit / (len(past) + 1)
	obs, err := s.EventObservations(ctx, node, 0, sinceNs, share, sim)
	if err != nil || len(past) == 0 {
		return obs, err
	}
	have := map[int64]bool{}
	for _, o := range obs {
		have[o.EventID] = true
	}
	for _, p := range past {
		more, err := s.observations(ctx, `SELECT e.id, e.node FROM events e WHERE e.node=? AND e.n_rx>=2 AND e.sim=? AND e.t_ns>=? AND e.t_ns<?
		    AND EXISTS(SELECT 1 FROM arrivals x WHERE x.event_id=e.id AND x.receiver=?) ORDER BY e.t_ns DESC LIMIT ?`,
			node, sim, max(sinceNs, p.Since*1e9), p.Until*1e9, p.Receiver, share)
		if err != nil {
			return nil, err
		}
		added := map[int64]bool{}
		for _, o := range more {
			if !have[o.EventID] {
				obs = append(obs, o)
				added[o.EventID] = true
			}
		}
		for id := range added {
			have[id] = true
		}
	}
	return obs, nil
}

// SetPlace records by hand that a receiver was somewhere from a time until
// its next recorded place (since 0 = from the beginning), replacing a place
// that starts at the same second. The side's automatic offsets were worked
// out with the old positions, so they start over; hand-set ones stay.
func (s *Store) SetPlace(id string, since int64, lat, lon, alt float64) error {
	return s.changePlaces(id, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT OR REPLACE INTO rx_places(receiver,since,lat,lon,alt,alat,alon,seen) 
			SELECT id,?,?,?,?,?,?,MAX(last_status,?) FROM receivers WHERE id=?`, since, lat, lon, alt, lat, lon, since, id)
		return err
	})
}

// RemovePlace forgets a recorded place; the one before it then lasts longer.
// The first place (since 0) can only be replaced.
func (s *Store) RemovePlace(id string, since int64) error {
	if since == 0 {
		return errors.New("the first place can be replaced, not removed")
	}
	return s.changePlaces(id, func(tx *sql.Tx) error {
		res, err := tx.Exec(`DELETE FROM rx_places WHERE receiver=? AND since=?`, id, since)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return sql.ErrNoRows
		}
		return nil
	})
}

func (s *Store) changePlaces(id string, change func(*sql.Tx) error) error {
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var sim bool
	if err := tx.QueryRow(`SELECT sim FROM receivers WHERE id=?`, id).Scan(&sim); err != nil {
		return err
	}
	if err := change(tx); err != nil {
		return err
	}
	// The receiver is now wherever its newest place says.
	if _, err := tx.Exec(`UPDATE receivers SET (lat,lon,alt)=(SELECT lat,lon,alt FROM rx_places WHERE receiver=? ORDER BY since DESC LIMIT 1) WHERE id=?`, id, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE receivers SET offset_ns=0, cal_at=0, cal_src='', cal_n=0, cal_mad=0 WHERE sim=? AND cal_src='auto'`, sim); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.InvalidateSim(sim)
	return nil
}

// prunePlaces drops places left before the oldest kept packet.
func (s *Store) prunePlaces(before int64) {
	s.DB.Exec(`DELETE FROM rx_places WHERE EXISTS(SELECT 1 FROM rx_places n WHERE n.receiver=rx_places.receiver AND n.since>rx_places.since AND n.since<?)`, before)
}

// ParseWhen reads a local "2006-01-02 15:04[:05]", or "start" for 0.
func ParseWhen(v string) (int64, error) {
	if v == "start" {
		return 0, nil
	}
	for _, f := range []string{"2006-01-02 15:04:05", "2006-01-02 15:04"} {
		if t, err := time.ParseInLocation(f, v, time.Local); err == nil {
			return t.Unix(), nil
		}
	}
	return 0, errors.New(`time: "YYYY-MM-DD HH:MM[:SS]" (local) or "start"`)
}
