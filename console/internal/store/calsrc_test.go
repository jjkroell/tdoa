package store

import (
	"path/filepath"
	"testing"
)

// Saving a receiver's form with its offset unchanged must not mark the offset as set
// by hand; a real change must. A database already holding a "manual" zero from the
// old form is reset on open, so automatic calibration applies its first answer in full.
func TestUnchangedOffsetIsNotManual(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	st.TouchReceiver("rx-a", "mqtt", false)
	st.TouchReceiver("rx-b", "mqtt", false)
	on, zero, hand := true, 0.0, 120.0
	if err := st.EditReceiver("rx-a", ReceiverEdit{Enabled: &on, OffsetNs: &zero}); err != nil {
		t.Fatal(err)
	}
	if err := st.EditReceiver("rx-b", ReceiverEdit{OffsetNs: &hand}); err != nil {
		t.Fatal(err)
	}
	a, _ := st.Receiver("rx-a")
	b, _ := st.Receiver("rx-b")
	if a.CalSrc != "" || a.CalAt != 0 {
		t.Errorf("unchanged offset marked %q at %d", a.CalSrc, a.CalAt)
	}
	if b.CalSrc != "manual" || b.OffsetNs != 120 {
		t.Errorf("hand-set offset: src %q offset %v", b.CalSrc, b.OffsetNs)
	}

	// The old console's leftover: a manual zero with no samples.
	st.DB.Exec(`UPDATE receivers SET cal_at=5, cal_src='manual', cal_n=0 WHERE id='rx-a'`)
	st.Close()
	if st, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	a, _ = st.Receiver("rx-a")
	b, _ = st.Receiver("rx-b")
	if a.CalSrc != "" || a.CalAt != 0 {
		t.Errorf("manual zero not reset: %q at %d", a.CalSrc, a.CalAt)
	}
	if b.CalSrc != "manual" {
		t.Errorf("real manual offset lost: %q", b.CalSrc)
	}
}
