package auth

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPassword(t *testing.T) {
	h, err := HashPassword("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if !CheckPassword(h, "correct horse battery") || CheckPassword(h, "correct horse batterY") || CheckPassword("", "") {
		t.Fatal("password check wrong")
	}
	if PasswordProblem("short", "") == "" || PasswordProblem("aaaaaaaaaaaaaaaa", "") == "" || PasswordProblem("jesse-is-great-1", "jesse") == "" {
		t.Fatal("weak password accepted")
	}
	if p := RandomPassword(); PasswordProblem(p, "") != "" {
		t.Fatalf("generated %q refused", p)
	}
}

func TestTOTP(t *testing.T) {
	// RFC 6238 test vector: secret "12345678901234567890", T=59 -> 94287082 (8 digits); 6 digits = 287082.
	sec := "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	at := time.Unix(59, 0)
	step, ok := CheckTOTP(sec, "287082", at, 0)
	if !ok || step != 1 {
		t.Fatalf("rfc vector: %v %d", ok, step)
	}
	if _, ok := CheckTOTP(sec, "287082", at, 1); ok {
		t.Fatal("replayed code accepted")
	}
	if _, ok := CheckTOTP(sec, "000000", at, 0); ok {
		t.Fatal("wrong code accepted")
	}
	if _, ok := CheckTOTP(sec, "287082", time.Unix(59+120, 0), 0); ok {
		t.Fatal("stale code accepted")
	}
}

func TestSealer(t *testing.T) {
	p := filepath.Join(t.TempDir(), "k")
	s, err := LoadOrCreateKey(p)
	if err != nil {
		t.Fatal(err)
	}
	c := s.Seal("JBSWY3DPEHPK3PXP")
	if got, err := s.Open(c); err != nil || got != "JBSWY3DPEHPK3PXP" {
		t.Fatalf("open %q %v", got, err)
	}
	if _, err := s.Open(c[:len(c)-2] + "AA"); err == nil {
		t.Fatal("tampered value opened")
	}
	os.Chmod(p, 0o644)
	if _, err := LoadOrCreateKey(p); err == nil {
		t.Fatal("world-readable key accepted")
	}
}

func TestLimiter(t *testing.T) {
	l := NewLimiter(6, 3)
	n := 0
	for i := 0; i < 10; i++ {
		if l.Allow("ip") {
			n++
		}
	}
	if n != 3 || !l.Allow("other") {
		t.Fatalf("allowed %d", n)
	}
}
