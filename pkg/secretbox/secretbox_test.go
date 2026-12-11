package secretbox

import (
	"crypto/hmac"
	"crypto/rand"
	"encoding/base64"
	"strings"
	"testing"
)

func testKey(t *testing.T) []byte {
	t.Helper()
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		t.Fatal(err)
	}
	return k
}

func TestRoundTrip(t *testing.T) {
	b, err := New(testKey(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range []string{"hello", "", strings.Repeat("x", 5000)} {
		s, err := b.Seal(in)
		if err != nil {
			t.Fatal(err)
		}
		out, err := b.Open(s)
		if err != nil || out != in {
			t.Fatalf("round trip failed: %v", err)
		}
	}
}

func TestSealIsRandomised(t *testing.T) {
	b, _ := New(testKey(t))
	a, _ := b.Seal("same")
	c, _ := b.Seal("same")
	if a == c {
		t.Fatal("two seals of the same text must differ")
	}
}

func TestTamperedFails(t *testing.T) {
	b, _ := New(testKey(t))
	s, _ := b.Seal("payload")
	raw, _ := base64.StdEncoding.DecodeString(s)
	raw[len(raw)-1] ^= 0x01
	if _, err := b.Open(base64.StdEncoding.EncodeToString(raw)); err == nil {
		t.Fatal("expected error for tampered input")
	}
}

func TestWrongKeyFails(t *testing.T) {
	b1, _ := New(testKey(t))
	b2, _ := New(testKey(t))
	s, _ := b1.Seal("payload")
	if _, err := b2.Open(s); err == nil {
		t.Fatal("expected error for wrong key")
	}
}

func TestBadKeyLength(t *testing.T) {
	if _, err := New(make([]byte, 16)); err == nil {
		t.Fatal("expected error for short key")
	}
}

func TestOpenMalformed(t *testing.T) {
	b, _ := New(testKey(t))
	for _, in := range []string{"", "!!notbase64!!", base64.StdEncoding.EncodeToString([]byte("short"))} {
		if _, err := b.Open(in); err == nil {
			t.Fatalf("expected error for %q", in)
		}
	}
}

func TestErrorsLeakNothing(t *testing.T) {
	k := testKey(t)
	b, _ := New(k)
	s, _ := b.Seal("super-secret-plaintext")
	b2, _ := New(testKey(t))
	_, err := b2.Open(s)
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), "super-secret-plaintext") {
		t.Fatal("error leaks plaintext")
	}
}

func TestSign(t *testing.T) {
	k1, k2 := testKey(t), testKey(t)
	b1, _ := New(k1)
	b1b, _ := New(k1)
	b2, _ := New(k2)
	msg := []byte("tenant|user|123")
	a := b1.Sign("state", msg)
	if len(a) != 32 {
		t.Fatalf("mac length %d", len(a))
	}
	if !hmac.Equal(a, b1.Sign("state", msg)) || !hmac.Equal(a, b1b.Sign("state", msg)) {
		t.Fatal("Sign is not deterministic for the same key, purpose and message")
	}
	if hmac.Equal(a, b1.Sign("other-purpose", msg)) {
		t.Fatal("different purposes gave the same MAC")
	}
	if hmac.Equal(a, b2.Sign("state", msg)) {
		t.Fatal("different keys gave the same MAC")
	}
	if hmac.Equal(a, b1.Sign("state", []byte("tenant|user|124"))) {
		t.Fatal("different messages gave the same MAC")
	}
}
