// SPDX-License-Identifier: AGPL-3.0-only

package auth

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/identity"
)

// JWTIssuer implements identity.TokenIssuer, signing tokens with HS256.
type JWTIssuer struct {
	secret []byte
}

// LoadOrCreateSecret reads the signing key from dataDir/secrets/jwt-signing-secret,
// generating a 32-byte random key and persisting it (0600) if the file is missing.
// A file shorter than 32 bytes is treated as corrupt and overwritten, which
// invalidates every token previously signed with it.
func LoadOrCreateSecret(dataDir string) ([]byte, error) {
	path := filepath.Join(dataDir, "secrets", "jwt-signing-secret")
	if b, err := os.ReadFile(path); err == nil && len(b) >= 32 {
		return b[:32], nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		return nil, err
	}
	return b, nil
}

// NewJWTIssuer expects a 32-byte secret as produced by LoadOrCreateSecret.
func NewJWTIssuer(secret []byte) *JWTIssuer { return &JWTIssuer{secret: secret} }

// Issue signs a JWT carrying sub, iat and exp claims; it returns the token
// string together with the exact expiry time it was given.
func (i *JWTIssuer) Issue(u *identity.User, ttl time.Duration, now time.Time) (string, time.Time, error) {
	exp := now.Add(ttl)
	claims := jwt.MapClaims{
		"sub": fmt.Sprint(u.ID),
		"iat": now.Unix(),
		"exp": exp.Unix(),
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	s, err := tok.SignedString(i.secret)
	return s, exp, err
}

// Verify checks the signature and validity period and returns the subject ID
// and iat. Any non-HMAC algorithm is rejected. Malformed tokens, failed
// signatures and expired tokens all yield ErrTokenInvalid; an iat earlier than
// the revocation watermark yields domain.ErrUnauthorized instead.
func (i *JWTIssuer) Verify(token string, revocationBefore time.Time) (int64, time.Time, error) {
	claims := jwt.MapClaims{}
	_, err := jwt.ParseWithClaims(token, claims, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, errors.New("unexpected signing method")
		}
		return i.secret, nil
	})
	if err != nil {
		return 0, time.Time{}, ErrTokenInvalid
	}
	sub, ok := claims["sub"].(string)
	if !ok {
		return 0, time.Time{}, ErrTokenInvalid
	}
	var id int64
	if _, err := fmt.Sscanf(sub, "%d", &id); err != nil {
		return 0, time.Time{}, ErrTokenInvalid
	}
	iatF, ok := claims["iat"].(float64)
	if !ok {
		return 0, time.Time{}, ErrTokenInvalid
	}
	iat := time.Unix(int64(iatF), 0)
	if iat.Before(revocationBefore) {
		return 0, time.Time{}, domain.ErrUnauthorized
	}
	return id, iat, nil
}

var _ identity.TokenIssuer = (*JWTIssuer)(nil)
