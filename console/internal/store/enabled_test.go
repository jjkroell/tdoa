package store

import (
	"path/filepath"
	"testing"
)

// New live receivers start switched off; simulated ones on; an existing
// receiver keeps whatever an admin set.
func TestNewReceiversStartOff(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateReceiver("rx-added", ""); err != nil {
		t.Fatal(err)
	}
	st.TouchReceiver("rx-heard", "mqtt", false)
	st.TouchReceiver("sim-rx1", "sim", true)
	on := true
	st.TouchReceiver("rx-old", "mqtt", false)
	if err := st.EditReceiver("rx-old", ReceiverEdit{Enabled: &on}); err != nil {
		t.Fatal(err)
	}
	st.TouchReceiver("rx-old", "mqtt", false) // heard again: stays on
	st.TouchReceiver("rx-added", "mqtt", false)
	for id, want := range map[string]bool{"rx-added": false, "rx-heard": false, "sim-rx1": true, "rx-old": true} {
		r, err := st.Receiver(id)
		if err != nil {
			t.Fatal(id, err)
		}
		if r.Enabled != want {
			t.Errorf("%s enabled=%v, want %v", id, r.Enabled, want)
		}
	}
}
