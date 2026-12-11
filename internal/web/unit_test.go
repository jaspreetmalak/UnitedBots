package web

import (
	"strings"
	"testing"
	"time"
)

func TestPasswordHashing(t *testing.T) {
	hash, err := HashPassword("correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(hash, "$argon2id$v=19$m=19456,t=2,p=1$") {
		t.Fatalf("hash = %q, want an argon2id PHC string with the documented parameters", hash)
	}
	if strings.Contains(hash, "correct horse") {
		t.Fatal("the hash contains the password")
	}
	if ok, err := CheckPassword(hash, "correct horse battery staple"); err != nil || !ok {
		t.Fatalf("the right password = %v, %v", ok, err)
	}
	if ok, err := CheckPassword(hash, "correct horse battery stapl"); err != nil || ok {
		t.Fatalf("a wrong password = %v, %v", ok, err)
	}
	again, _ := HashPassword("correct horse battery staple")
	if again == hash {
		t.Fatal("two hashes of one password are equal: the salt is not random")
	}
}

func TestCheckPasswordRefusesBadHashes(t *testing.T) {
	for name, hash := range map[string]string{
		"empty":           "",
		"plain text":      "hunter2",
		"other algorithm": "$argon2i$v=19$m=19456,t=2,p=1$c2FsdHNhbHQ$aGFzaGhhc2g",
		"old version":     "$argon2id$v=16$m=19456,t=2,p=1$c2FsdHNhbHQ$aGFzaGhhc2g",
		"huge memory":     "$argon2id$v=19$m=4194304,t=2,p=1$c2FsdHNhbHQ$aGFzaGhhc2g",
		"huge time":       "$argon2id$v=19$m=19456,t=1000,p=1$c2FsdHNhbHQ$aGFzaGhhc2g",
		"zero threads":    "$argon2id$v=19$m=19456,t=2,p=0$c2FsdHNhbHQ$aGFzaGhhc2g",
		"bad salt":        "$argon2id$v=19$m=19456,t=2,p=1$!!!$aGFzaGhhc2g",
		"empty key":       "$argon2id$v=19$m=19456,t=2,p=1$c2FsdHNhbHQ$",
	} {
		if ok, err := CheckPassword(hash, "anything"); ok || err == nil {
			t.Errorf("%s: CheckPassword = %v, %v; want false and an error", name, ok, err)
		}
	}
}

func TestKeyedLimiter(t *testing.T) {
	now := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	l := newKeyedLimiter(2, time.Minute, func() time.Time { return now })

	if !l.Allow("a") || !l.Allow("a") {
		t.Fatal("the first two calls must pass")
	}
	if l.Allow("a") {
		t.Fatal("the third call in the window must be refused")
	}
	if !l.Allow("b") {
		t.Fatal("one key's count must not affect another key")
	}
	now = now.Add(59 * time.Second)
	if l.Allow("a") {
		t.Fatal("still inside the window")
	}
	now = now.Add(2 * time.Second)
	if !l.Allow("a") {
		t.Fatal("a new window must allow again")
	}
	l.Allow("a")
	l.Reset("a")
	if !l.Allow("a") {
		t.Fatal("Reset must clear the count")
	}
}

func TestValidEmail(t *testing.T) {
	for _, ok := range []string{"a@b.co", "first.last+tag@example.com"} {
		if !validEmail(ok) {
			t.Errorf("validEmail(%q) = false", ok)
		}
	}
	for _, bad := range []string{"", "a", "a@b", "@b.co", "a b@c.de", "Name <a@b.co>", "a@b.co, c@d.co",
		strings.Repeat("a", 250) + "@b.co"} {
		if validEmail(bad) {
			t.Errorf("validEmail(%q) = true", bad)
		}
	}
}
