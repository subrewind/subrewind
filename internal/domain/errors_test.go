// SPDX-License-Identifier: AGPL-3.0-only

package domain

import (
	"errors"
	"testing"
)

// ErrInvalidUsername / ErrInvalidPassword must satisfy two things at once:
//  1. errors.Is(err, ErrInvalid) holds — the interface layer maps it to
//     422 + validation_failed, and that part must not change;
//  2. the message is specific (no longer the bare word "invalid") so callers
//     that bypass the UI can tell what was wrong.
func TestSpecificInvalidErrors(t *testing.T) {
	for _, err := range []error{ErrInvalidUsername, ErrInvalidPassword} {
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("errors.Is(%v, ErrInvalid) = false, want true (the interface layer's 422 mapping depends on it)", err)
		}
		if got := err.Error(); got == ErrInvalid.Error() {
			t.Errorf("message identical to bare ErrInvalid (%q); it should state the specific reason", got)
		}
	}
	if ErrInvalidUsername.Error() == ErrInvalidPassword.Error() {
		t.Errorf("the two specific errors must not share a message: %q", ErrInvalidUsername)
	}
	if errors.Is(ErrInvalid, ErrInvalidUsername) {
		t.Error("bare ErrInvalid must not match the specific flavor (direction must not be reversed)")
	}
}
