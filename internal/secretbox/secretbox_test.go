package secretbox

import (
	"bytes"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

func testBox(t *testing.T, fill byte) *Box {
	t.Helper()
	box, err := New(bytes.Repeat([]byte{fill}, KeySize))
	if err != nil {
		t.Fatal(err)
	}
	return box
}

func TestSealThenOpen(t *testing.T) {
	box := testBox(t, 1)
	secret := []byte("a trigger token that must stay secret")

	sealed, err := box.Seal(secret, "row 1")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, secret) || bytes.Contains(sealed, []byte("trigger")) {
		t.Fatal("the sealed message contains the plaintext")
	}
	got, err := box.Open(sealed, "row 1")
	if err != nil || !bytes.Equal(got, secret) {
		t.Fatalf("Open = %q, %v", got, err)
	}

	// The same message sealed twice differs: the nonce is random.
	again, _ := box.Seal(secret, "row 1")
	if bytes.Equal(sealed, again) {
		t.Fatal("two seals of one message are equal")
	}
}

func TestOpenRefusesAnythingElse(t *testing.T) {
	box := testBox(t, 1)
	sealed, err := box.Seal([]byte("secret"), "row 1")
	if err != nil {
		t.Fatal(err)
	}
	flipped := bytes.Clone(sealed)
	flipped[len(flipped)-1] ^= 1
	wrongVersion := bytes.Clone(sealed)
	wrongVersion[0] = 2

	for name, try := range map[string]func() ([]byte, error){
		"another key":     func() ([]byte, error) { return testBox(t, 2).Open(sealed, "row 1") },
		"another context": func() ([]byte, error) { return box.Open(sealed, "row 2") },
		"a changed byte":  func() ([]byte, error) { return box.Open(flipped, "row 1") },
		"a cut message":   func() ([]byte, error) { return box.Open(sealed[:len(sealed)-4], "row 1") },
		"another version": func() ([]byte, error) { return box.Open(wrongVersion, "row 1") },
		"nothing":         func() ([]byte, error) { return box.Open(nil, "row 1") },
	} {
		if got, err := try(); !errors.Is(err, ErrOpen) || got != nil {
			t.Errorf("%s: Open = %q, %v; want ErrOpen", name, got, err)
		}
	}
}

func TestParseKey(t *testing.T) {
	raw := bytes.Repeat([]byte{0xfb}, KeySize)
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		key, err := ParseKey(" " + enc.EncodeToString(raw) + "\n")
		if err != nil || !bytes.Equal(key, raw) {
			t.Errorf("ParseKey(%s) = %x, %v", enc.EncodeToString(raw), key, err)
		}
	}
	for name, bad := range map[string]string{
		"too short":  base64.StdEncoding.EncodeToString(raw[:16]),
		"too long":   base64.StdEncoding.EncodeToString(append(raw, 1)),
		"not base64": "this is not a key!!",
		"empty":      "",
	} {
		key, err := ParseKey(bad)
		if err == nil || key != nil {
			t.Errorf("%s: ParseKey accepted it", name)
		} else if bad != "" && strings.Contains(err.Error(), bad) {
			t.Errorf("%s: the error repeats the key: %v", name, err)
		}
	}
	if _, err := New(raw[:31]); err == nil {
		t.Error("New accepted a 31-byte key")
	}
}

func TestNewKeyMakesKeysParseKeyReads(t *testing.T) {
	seen := map[string]bool{}
	for range 20 {
		encoded, err := NewKey()
		if err != nil {
			t.Fatalf("NewKey: %v", err)
		}
		if seen[encoded] {
			t.Fatalf("NewKey returned the same key twice")
		}
		seen[encoded] = true
		key, err := ParseKey(encoded)
		if err != nil {
			t.Fatalf("ParseKey refused a key from NewKey: %v", err)
		}
		if _, err := New(key); err != nil {
			t.Fatalf("New refused a key from NewKey: %v", err)
		}
	}
}
