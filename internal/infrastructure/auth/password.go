// SPDX-License-Identifier: AGPL-3.0-only

// Package auth provides argon2id password hashing and JWT issuing/verification.
package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/argon2"

	"github.com/subrewind/subrewind/internal/domain/identity"
)

// Argon2id parameters (second recommended option from RFC 9106: m=64MiB, t=3, p=4).
const (
	argonMemory  = 64 * 1024
	argonTime    = 3
	argonThreads = 4
	argonKeyLen  = 32
	argonSaltLen = 16
)

// Argon2Hasher implements identity.PasswordHasher using argon2id.
type Argon2Hasher struct{}

var _ identity.PasswordHasher = (*Argon2Hasher)(nil)

// NewArgon2Hasher uses the package-level fixed Argon2id parameters; the hasher
// holds no per-instance state.
func NewArgon2Hasher() *Argon2Hasher { return &Argon2Hasher{} }

// Hash returns an encoding of the form
// "argon2id$v=19$m=65536,t=3,p=4$salt$hash".
func (h *Argon2Hasher) Hash(password string) (string, error) {
	salt := make([]byte, argonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key := argon2.IDKey([]byte(password), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	return fmt.Sprintf("argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, argonMemory, argonTime, argonThreads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key)), nil
}

// Verify reports whether password matches an encoded hash produced by Hash.
// The final comparison is constant time so that timing cannot leak the match.
func (h *Argon2Hasher) Verify(password, encoded string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 5 || parts[0] != "argon2id" {
		return false
	}
	var version int
	if _, err := fmt.Sscanf(parts[1], "v=%d", &version); err != nil {
		return false
	}
	var memory, time uint32
	var threads uint8
	if _, err := fmt.Sscanf(parts[2], "m=%d,t=%d,p=%d", &memory, &time, &threads); err != nil {
		return false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[3])
	if err != nil {
		return false
	}
	want, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return false
	}
	got := argon2.IDKey([]byte(password), salt, time, memory, threads, uint32(len(want)))
	if len(got) != len(want) {
		return false
	}
	return subtle.ConstantTimeCompare(got, want) == 1
}

// ErrTokenInvalid is returned when a token is malformed, forged or expired.
var ErrTokenInvalid = errors.New("token invalid")
