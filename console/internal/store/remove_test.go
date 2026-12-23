package store

import (
	"path/filepath"
	"testing"
)

// Three receivers; one transmission heard by all three, one by a and b, one by
// a alone. Removing a with its data must leave two transmissions (b+c, b) and
// recount the node; removing it with data kept must change nothing but the row.
func setupRemove(t *testing.T) *Store {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	for _, id := range []string{"rx-a", "rx-b", "rx-c"} {
		if err := st.CreateReceiver(id, ""); err != nil {
			t.Fatal(err)
		}
	}
	st.SetReceiverLogin("rx-a", []byte("hash"))
	st.DB.Exec(`INSERT INTO rx_hist(receiver,t,sats,locked) VALUES('rx-a',1,9,1)`)
	ev := func(t0 int64, rxs ...string) {
		var arr []Arrival
		for i, r := range rxs {
			arr = append(arr, Arrival{Receiver: r, TNs: t0 + int64(i)*1000})
		}
		if _, err := st.SaveEvent(NewEvent{TNs: t0, Node: "pk:N", IDBytes: 1, Prefix: "AA", Raw: []byte{1, 2}, Arrivals: arr}); err != nil {
			t.Fatal(err)
		}
	}
	ev(1_000_000_000_000, "rx-a", "rx-b", "rx-c")
	ev(2_000_000_000_000, "rx-a", "rx-b")
	ev(3_000_000_000_000, "rx-a")
	st.DB.Exec(`UPDATE nodes SET est_lat=49, est_lon=-123, est_at=5`)
	return st
}

func count(t *testing.T, st *Store, q string, args ...any) int {
	t.Helper()
	var n int
	if err := st.DB.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestRemoveReceiverKeepData(t *testing.T) {
	st := setupRemove(t)
	if _, err := st.RemoveReceiver("rx-a", false); err != nil {
		t.Fatal(err)
	}
	r, err := st.Receiver("rx-a")
	if err != nil || !r.Removed || r.Login {
		t.Fatalf("want removed, no login; got %+v %v", r, err)
	}
	if _, ok := st.ReceiverLoginHash("rx-a"); ok {
		t.Fatal("login still accepted")
	}
	if n := count(t, st, `SELECT COUNT(*) FROM arrivals WHERE receiver='rx-a'`); n != 3 {
		t.Fatalf("arrivals kept: %d, want 3", n)
	}
	if n := count(t, st, `SELECT COUNT(*) FROM events`); n != 3 {
		t.Fatalf("events: %d, want 3", n)
	}
	ok, err := st.RestoreReceiver("rx-a", "back")
	if err != nil || !ok {
		t.Fatal("restore failed", err)
	}
	if r, _ := st.Receiver("rx-a"); r.Removed || r.Name != "back" {
		t.Fatalf("restore: %+v", r)
	}
	if ok, _ := st.RestoreReceiver("rx-b", ""); ok {
		t.Fatal("restored a receiver that was never removed")
	}
}

func TestRemoveReceiverDeleteData(t *testing.T) {
	st := setupRemove(t)
	res, err := st.RemoveReceiver("rx-a", true)
	if err != nil {
		t.Fatal(err)
	}
	if res.Arrivals != 3 || res.Events != 1 || res.Updated != 2 {
		t.Fatalf("removal %+v, want 3 arrivals, 1 event deleted, 2 updated", res)
	}
	if _, err := st.Receiver("rx-a"); err == nil {
		t.Fatal("row still there")
	}
	for q, want := range map[string]int{
		`SELECT COUNT(*) FROM arrivals WHERE receiver='rx-a'`:   0,
		`SELECT COUNT(*) FROM rx_hist WHERE receiver='rx-a'`:    0,
		`SELECT COUNT(*) FROM events`:                           2,
		`SELECT COUNT(*) FROM raws`:                             2,
		`SELECT n_rx FROM events WHERE t_ns=1000000001000`:      2, // b+c left; earliest is now b's time
		`SELECT n_rx FROM events WHERE t_ns=2000000001000`:      1,
		`SELECT COUNT(*) FROM events WHERE fix_lat IS NOT NULL`: 0,
		`SELECT events FROM nodes WHERE key='pk:N'`:             2,
		`SELECT multi FROM nodes WHERE key='pk:N'`:              1,
		`SELECT est_at FROM nodes WHERE key='pk:N'`:             0,
		`SELECT COUNT(*) FROM arrivals`:                         3,
	} {
		if n := count(t, st, q); n != want {
			t.Errorf("%s = %d, want %d", q, n, want)
		}
	}
	if _, err := st.RemoveReceiver("rx-a", true); err == nil {
		t.Fatal("removing twice should fail")
	}
	// The last shared transmission goes: the node's estimate goes with it.
	if _, err := st.RemoveReceiver("rx-c", true); err != nil {
		t.Fatal(err)
	}
	if n := count(t, st, `SELECT COUNT(*) FROM nodes WHERE key='pk:N' AND est_lat IS NULL AND multi=0`); n != 1 {
		t.Fatal("estimate kept with no shared transmissions left")
	}
}
