// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"strings"
	"testing"

	"github.com/subrewind/subrewind/api"
	"github.com/subrewind/subrewind/internal/application"
)

// TestRoutesMatchContract asserts that the registered routes and the endpoints in
// api/openapi.yaml are exactly equal: a path in the contract but not implemented
// is missing, one implemented but not in the contract is extra — both are errors.
// /api/docs is excluded from the comparison (a rendered page, not in the contract).
// The .vtt route is compared with the suffix stripped on both sides: chi cannot
// match a parameter segment that carries a suffix, so the subtitle route is
// registered as {setId} and the handler strips ".vtt" (both URLs are accepted).
func TestRoutesMatchContract(t *testing.T) {
	contract := parseContractPaths(string(api.OpenAPI))
	impl := map[string]bool{}
	s := &Server{}
	for _, r := range s.Routes() {
		impl[r.Method+" "+normalizeRoutePath(r.Path)] = true
	}
	normalized := map[string]bool{}
	for k := range contract {
		method, path, _ := strings.Cut(k, " ")
		normalized[method+" "+normalizeRoutePath(path)] = true
	}
	contract = normalized
	// Missing: in the contract but not implemented.
	for k := range contract {
		if !impl[k] {
			t.Errorf("contract path not implemented: %s", k)
		}
	}
	// Extra: implemented but not in the contract.
	for k := range impl {
		if !contract[k] {
			t.Errorf("implemented path not in contract: %s", k)
		}
	}
}

// TestContractVersionMatchesApplication keeps openapi.yaml's info.version equal to
// application.ContractVersion: the frontend generates types from the former and
// the backend handshakes with the latter, so a split between the two would make
// the handshake fail forever.
func TestContractVersionMatchesApplication(t *testing.T) {
	want := "  version: " + application.ContractVersion
	if !strings.Contains(string(api.OpenAPI), "\n"+want+"\n") {
		t.Errorf("openapi.yaml info.version must be %q (application.ContractVersion)", application.ContractVersion)
	}
}

// normalizeRoutePath makes the subtitle route comparable: the contract writes
// {setId}.vtt while the router registers {setId}, and the handler accepts both.
func normalizeRoutePath(p string) string {
	return strings.TrimSuffix(p, ".vtt")
}

// parseContractPaths naively parses openapi.yaml's paths/method lines (paths at
// indent 2, methods at indent 4). No yaml library is pulled in: the contract is
// handwritten with fixed indentation, so plain line parsing is enough, and if the
// format ever changes this test fails first.
func parseContractPaths(yaml string) map[string]bool {
	out := map[string]bool{}
	lines := strings.Split(yaml, "\n")
	inPaths := false
	currentPath := ""
	for _, line := range lines {
		if line == "paths:" {
			inPaths = true
			continue
		}
		if inPaths {
			// The next top-level section (components: etc.) ends the paths block.
			if !strings.HasPrefix(line, " ") && strings.TrimSpace(line) != "" && strings.HasSuffix(line, ":") {
				inPaths = false
				continue
			}
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(line, "  /") && strings.HasSuffix(trimmed, ":") {
				currentPath = strings.TrimSuffix(trimmed, ":")
				continue
			}
			for _, m := range []string{"get:", "post:", "put:", "patch:", "delete:"} {
				if trimmed == m && strings.HasPrefix(line, "    ") && currentPath != "" {
					out[strings.ToUpper(strings.TrimSuffix(m, ":"))+" "+currentPath] = true
				}
			}
		}
	}
	return out
}
