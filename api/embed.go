// SPDX-License-Identifier: AGPL-3.0-only

package api

import _ "embed"

// OpenAPI is the compile-time embedded copy of api/openapi.yaml, the single
// source of truth for the API contract, served verbatim at /api/v1/openapi.yaml.
//
//go:embed openapi.yaml
var OpenAPI []byte
