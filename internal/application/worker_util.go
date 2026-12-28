// SPDX-License-Identifier: AGPL-3.0-only

package application

import "encoding/json"

func jsonUnmarshalScope(s string, sc *JobScope) error {
	return json.Unmarshal([]byte(s), sc)
}
