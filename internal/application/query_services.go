// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"time"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/settings"
)

// isoNow is the settings write timestamp as a string (RFC3339Nano, taken from
// the injected clock): it is exactly what user_settings.updated_at stores.
func isoNow(clock domain.Clock) string { return clock.Now().Format(time.RFC3339Nano) }

// SettingsService reads and writes cross-device settings.
type SettingsService struct {
	repo  settingsRepo
	clock domain.Clock
	tx    domain.TxManager
}

type settingsRepo interface {
	LoadMap(ctx domain.Context, owner domain.OwnerID) (map[string]string, error)
	Put(ctx domain.Context, owner domain.OwnerID, key settings.Key, value string, now string) error
}

// NewSettingsService builds the service; tx is the transaction port and must be
// non-nil — PATCH of several keys relies on it for all-or-nothing writes.
func NewSettingsService(repo settingsRepo, clock domain.Clock, tx domain.TxManager) *SettingsService {
	return &SettingsService{repo: repo, clock: clock, tx: tx}
}

// LoadMap reads all settings, defaults included.
func (s *SettingsService) LoadMap(ctx domain.Context, owner domain.OwnerID) (map[string]string, error) {
	return s.repo.LoadMap(ctx, owner)
}

// Patch validates and writes settings, returning the full map. Unregistered
// keys are rejected with ErrInvalid (HTTP 422).
//
// All keys are written inside one transaction, so a mid-way failure leaves no
// partial write. The read-back happens after commit: the caller gets the
// post-commit snapshot.
func (s *SettingsService) Patch(ctx domain.Context, owner domain.OwnerID, m map[string]string) (map[string]string, error) {
	for k, v := range m {
		key := settings.Key(k)
		if !settings.Writable(key) {
			return nil, domain.ErrInvalid
		}
		if !settings.Validate(key, v) {
			return nil, domain.ErrInvalid
		}
	}
	now := isoNow(s.clock)
	err := s.tx.WithTx(ctx, func(tctx domain.Context) error {
		for k, v := range m {
			if err := s.repo.Put(tctx, owner, settings.Key(k), v, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.repo.LoadMap(ctx, owner)
}

// SystemService serves the handshake info.
type SystemService struct {
	users userCountRepo
}

type userCountRepo interface {
	Count(ctx domain.Context) (int64, error)
}

// NewSystemService builds the handshake use case.
func NewSystemService(users userCountRepo) *SystemService {
	return &SystemService{users: users}
}

// SystemInfo is the domain shape of the handshake response.
type SystemInfo struct {
	ContractVersion  string
	ServerVersion    string
	UserBootstrapped bool
	Languages        []string
}

// ServerVersion is the server version: a hardcoded package constant, not
// injected via ldflags; bump it here by hand when releasing.
const ServerVersion = "0.1.0"

// ContractVersion is the API contract version: a hardcoded package constant,
// matching api/openapi.yaml's info.version.
const ContractVersion = "1.0.0"

// Info assembles the handshake info. Languages lists the languages the server
// supports: English only in this first version (the language service is the
// spaCy en model). A fresh slice is returned every call, so callers mutating
// it cannot pollute later responses.
func (s *SystemService) Info(ctx domain.Context) (*SystemInfo, error) {
	n, err := s.users.Count(ctx)
	if err != nil {
		return nil, err
	}
	return &SystemInfo{
		ContractVersion:  ContractVersion,
		ServerVersion:    ServerVersion,
		UserBootstrapped: n > 0,
		Languages:        []string{"en"},
	}, nil
}
