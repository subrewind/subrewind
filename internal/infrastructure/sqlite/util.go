// SPDX-License-Identifier: AGPL-3.0-only

package sqlite

import (
	"database/sql"
	"time"

	_ "modernc.org/sqlite" // registers the "sqlite" driver for sql.Open as a side effect
)

// isoNowT returns the current moment (UTC, RFC3339Nano) used by repositories to
// stamp rows, so every timestamp column in the database shares one source and
// format.
func isoNowT() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// nullStr maps a string to a nullable TEXT column: the empty string is stored
// as NULL.
func nullStr(s string) sql.NullString {
	if s == "" {
		return sql.NullString{Valid: false}
	}
	return sql.NullString{String: s, Valid: true}
}

// nullInt64 maps an optional int64 to a nullable INTEGER column; nil is stored
// as NULL.
func nullInt64(p *int64) sql.NullInt64 {
	if p == nil {
		return sql.NullInt64{Valid: false}
	}
	return sql.NullInt64{Int64: *p, Valid: true}
}

// nullInt maps an optional int to a nullable INTEGER column; nil is stored as
// NULL.
func nullInt(p *int) sql.NullInt64 {
	if p == nil {
		return sql.NullInt64{Valid: false}
	}
	return sql.NullInt64{Int64: int64(*p), Valid: true}
}
