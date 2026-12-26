// SPDX-License-Identifier: AGPL-3.0-only

package sqlite

import (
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
