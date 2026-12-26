// SPDX-License-Identifier: AGPL-3.0-only

package auth

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/identity"
)

func TestArgon2HashAndVerify(t *testing.T) {
	h := NewArgon2Hasher()
	hash, err := h.Hash("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if !h.Verify("correct horse battery", hash) {
		t.Error("correct password must verify")
	}
	if h.Verify("wrong password", hash) {
		t.Error("wrong password must not verify")
	}
	// A different salt must produce a different hash.
	hash2, _ := h.Hash("correct horse battery")
	if hash == hash2 {
		t.Error("salts must differ")
	}
	// Malformed input must fail rather than panic.
	if h.Verify("x", "garbage") {
		t.Error("garbage hash must not verify")
	}
}

func TestLoadOrCreateSecret(t *testing.T) {
	dir := t.TempDir()
	s1, err := LoadOrCreateSecret(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(s1) != 32 {
		t.Fatalf("secret len = %d", len(s1))
	}
	// The key file must not be world-readable.
	info, err := os.Stat(filepath.Join(dir, "secrets", "jwt-signing-secret"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("secret perm = %v", info.Mode().Perm())
	}
	// A second call must return the same key.
	s2, _ := LoadOrCreateSecret(dir)
	if string(s1) != string(s2) {
		t.Error("secret must be stable across restarts")
	}
}

func TestJWTIssueAndVerify(t *testing.T) {
	secret := make([]byte, 32)
	for i := range secret {
		secret[i] = byte(i)
	}
	issuer := NewJWTIssuer(secret)
	u := &identity.User{ID: 42}
	now := time.Now().UTC()
	token, exp, err := issuer.Issue(u, 7*24*time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	if !exp.After(now) {
		t.Error("exp must be in the future")
	}
	sub, iat, err := issuer.Verify(token, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if sub != 42 {
		t.Errorf("sub = %d", sub)
	}
	if iat.Unix() != now.Unix() {
		t.Errorf("iat = %v, want ~%v", iat, now)
	}
}

func TestJWTWatermark(t *testing.T) {
	secret := make([]byte, 32)
	issuer := NewJWTIssuer(secret)
	u := &identity.User{ID: 7}
	now := time.Now().UTC()

	old, _, _ := issuer.Issue(u, time.Hour, now)
	fresh, _, _ := issuer.Issue(u, time.Hour, now.Add(time.Minute))

	// With the watermark at now+30s, the old token (iat before the watermark)
	// must be rejected and the fresh token must pass.
	watermark := now.Add(30 * time.Second)
	if _, _, err := issuer.Verify(old, watermark); err != domain.ErrUnauthorized {
		t.Errorf("old token before watermark must be unauthorized, got %v", err)
	}
	if _, _, err := issuer.Verify(fresh, watermark); err != nil {
		t.Errorf("fresh token after watermark must pass, got %v", err)
	}
}

func TestJWTExpiry(t *testing.T) {
	secret := make([]byte, 32)
	issuer := NewJWTIssuer(secret)
	u := &identity.User{ID: 1}
	expired, _, _ := issuer.Issue(u, -time.Hour, time.Now().UTC()) // already expired
	if _, _, err := issuer.Verify(expired, time.Time{}); err == nil {
		t.Error("expired token must fail")
	}
}

func TestJWTBadSignature(t *testing.T) {
	secret1 := make([]byte, 32)
	secret2 := make([]byte, 32)
	secret2[0] = 1
	issuerA := NewJWTIssuer(secret1)
	issuerB := NewJWTIssuer(secret2)
	token, _, _ := issuerA.Issue(&identity.User{ID: 1}, time.Hour, time.Now().UTC())
	if _, _, err := issuerB.Verify(token, time.Time{}); err == nil {
		t.Error("forged token must fail")
	}
}

func TestJWTGarbage(t *testing.T) {
	issuer := NewJWTIssuer(make([]byte, 32))
	for _, bad := range []string{"", "not.a.token", "a.b.c"} {
		if _, _, err := issuer.Verify(bad, time.Time{}); err == nil {
			t.Errorf("garbage token %q must fail", bad)
		}
	}
}
