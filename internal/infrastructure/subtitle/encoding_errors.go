// SPDX-License-Identifier: AGPL-3.0-only

package subtitle

import "errors"

// ErrEncodingDetectFailed is returned when no charset can be determined.
var ErrEncodingDetectFailed = errors.New("encoding detection failed")
