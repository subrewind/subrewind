// SPDX-License-Identifier: AGPL-3.0-only

package identity

import (
	"testing"
	"time"
)

// Length is counted in characters, not bytes. The macOS client's
// AccountInputRules applies the same rule with Swift's count. Before 2026-12-13
// this used len() (bytes), contradicting the comment's "characters": 7 CJK
// characters are 21 bytes and the server accepted them, while an "8 bytes" rule
// is unexplainable to users.
//
// Known discrepancy: Go counts runes (Unicode code points) while Swift's count
// counts grapheme clusters (what a user perceives as one character). "e +
// combining acute" is 1 grapheme cluster but 2 runes, so passwords with
// combining characters count slightly higher on the macOS client — it is the
// stricter side and never accepts a value the server rejects. Not unified:
// combining characters in passwords are rare, and the two sides agree otherwise.
//
// Test data is generated with repeating() rather than hand-counted — hand
// counting got it wrong twice.

func TestPasswordLengthCountsRunesNotBytes(t *testing.T) {
	cases := []struct {
		name string
		pw   string
		want bool
	}{
		{"7 ASCII chars: too few", "1234567", false},
		{"8 ASCII chars: exactly", "12345678", true},
		{"7 CJK chars (21 bytes): fewer than 8 by character count", string(repeating('密', 7)), false},
		{"8 CJK chars (24 bytes): exactly 8 by character count", string(repeating('密', 8)), true},
		{"8 kana (24 bytes): exactly 8 by character count", string(repeating('あ', 8)), true},
		{"256 chars: upper bound", string(repeating('a', 256)), true},
		{"257 chars: over the bound", string(repeating('a', 257)), false},
	}
	for _, c := range cases {
		if got := ValidatePassword(c.pw); got != c.want {
			t.Errorf("%s: ValidatePassword(%q) = %v, want %v (runes=%d bytes=%d)",
				c.name, c.pw, got, c.want, len([]rune(c.pw)), len(c.pw))
		}
	}
}

func TestUsernameLengthCountsRunesNotBytes(t *testing.T) {
	cases := []struct {
		name string
		user string
		want bool
	}{
		{"empty: rejected", "", false},
		{"1 char", "a", true},
		{"64 ASCII chars", string(repeating('a', 64)), true},
		{"65 ASCII chars", string(repeating('a', 65)), false},
		{"64 CJK chars (192 bytes): exactly 64 by character count", string(repeating('字', 64)), true},
		{"65 CJK chars", string(repeating('字', 65)), false},
	}
	for _, c := range cases {
		if got := ValidateUsername(c.user); got != c.want {
			t.Errorf("%s: ValidateUsername(%q) = %v, want %v", c.name, c.user, got, c.want)
		}
	}
}

func repeating(r rune, n int) []rune {
	out := make([]rune, n)
	for i := range out {
		out[i] = r
	}
	return out
}

// Revocation watermark: a token issued before the watermark can neither be
// issued again nor renew; one issued at or after it can. This is the entire
// basis on which "log out all devices" / "reset password" take effect.
func TestUserTokenMethodsFollowRevocationWatermark(t *testing.T) {
	watermark := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	u := &User{TokensRevokedBefore: watermark}

	before := watermark.Add(-time.Nanosecond)
	if u.CanIssueToken(before) {
		t.Error("issued before the watermark: must not be issuable")
	}
	if u.CanRenewToken(before) {
		t.Error("issued before the watermark: must not be renewable (renewal inherits the old token's revocation status)")
	}
	// At the watermark: valid (the boundary sits inside "not before"; a token
	// issued right after a reset has iat == watermark).
	if !u.CanIssueToken(watermark) {
		t.Error("issued at the watermark: must be issuable")
	}
	if !u.CanRenewToken(watermark) {
		t.Error("issued at the watermark: must be renewable")
	}
	if !u.CanIssueToken(watermark.Add(time.Hour)) {
		t.Error("issued after the watermark: must be issuable")
	}
}

func TestUserChangePasswordAndRevokeUpdateFields(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Hour)
	u := &User{PasswordHash: "old", TokensRevokedBefore: t0}

	u.ChangePassword("new")
	if u.PasswordHash != "new" {
		t.Errorf("ChangePassword: hash=%q", u.PasswordHash)
	}
	if !u.TokensRevokedBefore.Equal(t0) {
		t.Error("ChangePassword must not move the watermark (changing a password does not revoke; revoking is RevokeTokensBefore's job)")
	}

	u.RevokeTokensBefore(t1)
	if !u.TokensRevokedBefore.Equal(t1) {
		t.Errorf("RevokeTokensBefore: watermark=%v", u.TokensRevokedBefore)
	}
	// Aggregate methods leave updated_at alone: the repository stamps it on Save
	// (the same source as every other table).
	if !u.UpdatedAt.IsZero() {
		t.Errorf("aggregate methods must not set updated_at (the repository stamps it), got %v", u.UpdatedAt)
	}
}

func TestNewUserStartsWithEpochWatermark(t *testing.T) {
	// A new user's revocation watermark must start at the Unix epoch, not the
	// zero time.Time (year 0001). Save persists every aggregate field; a zero
	// value would land 0001 in a column whose default is 1970, breaking the
	// correspondence with users.tokens_revoked_before.
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	u := NewUser("u", "hash")

	if !u.TokensRevokedBefore.Equal(time.Unix(0, 0)) {
		t.Errorf("a new user's watermark should start at the Unix epoch, got %v", u.TokensRevokedBefore)
	}
	if u.ID != 0 {
		t.Errorf("a new user is not yet persisted, ID should be 0, got %d", u.ID)
	}
	// created_at / updated_at are not assigned here — the repository stamps them on Save.
	if !u.CreatedAt.IsZero() || !u.UpdatedAt.IsZero() {
		t.Errorf("NewUser must not assign timestamps (the repository stamps them), got created=%v updated=%v", u.CreatedAt, u.UpdatedAt)
	}
	// Any real issue time is later than the epoch: a new user's tokens are not
	// revoked by mistake.
	if !u.CanIssueToken(now) {
		t.Error("the epoch watermark must not revoke tokens issued by a new user")
	}
}
