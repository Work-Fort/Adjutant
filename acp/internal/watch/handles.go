// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

const (
	handleClaimTimeout   = 10 * time.Second
	handleReleaseTimeout = 5 * time.Second
)

var knownRuntimeTokens = map[string]struct{}{
	"acp":         {},
	"agy":         {},
	"antigravity": {},
	"claude":      {},
	"codex":       {},
	"gemini":      {},
	"generic":     {},
	"openai":      {},
	"opencode":    {},
}

type handleActionResponse struct {
	Slug           string `json:"slug"`
	Holder         string `json:"holder"`
	PreviousHolder string `json:"previous_holder"`
	Changed        bool   `json:"changed"`
}

// ResolveHandle determines the Sharkfin role handle to claim for agentName.
// When overrideSet is true, override is returned trimmed (empty means skip).
// Otherwise, an identity matching agent-<project>-<runtime> returns <project>;
// identities with trailing role suffixes (agent-<project>-<runtime>-<role>) or
// non-matching shapes return "".
func ResolveHandle(agentName, override string, overrideSet bool) string {
	if overrideSet {
		return strings.TrimSpace(override)
	}
	name := strings.TrimSpace(agentName)
	if !strings.HasPrefix(name, "agent-") {
		return ""
	}
	parts := strings.Split(strings.TrimPrefix(name, "agent-"), "-")
	for i, part := range parts {
		if _, ok := knownRuntimeTokens[part]; ok {
			if i == 0 || i != len(parts)-1 {
				return ""
			}
			return strings.Join(parts[:i], "-")
		}
	}
	return ""
}

// ClaimHandle attempts a best-effort fail-open role handle claim at boot.
// It logs outcomes via logf and returns true when the claim succeeded cleanly.
func ClaimHandle(ctx context.Context, sharkfinBin, handle string, logf func(string, ...any)) bool {
	if handle == "" {
		return false
	}
	if sharkfinBin == "" {
		sharkfinBin = "sharkfin"
	}

	claimCtx, cancel := context.WithTimeout(ctx, handleClaimTimeout)
	defer cancel()

	res, stderr, err := runHandleCLI(claimCtx, sharkfinBin, "claim", handle)
	if err == nil {
		if logf != nil {
			if res.Changed {
				if res.PreviousHolder != "" {
					logf("sharkfin: claimed handle @%s (previous holder: %s)", handle, res.PreviousHolder)
				} else {
					logf("sharkfin: claimed handle @%s", handle)
				}
			} else {
				logf("sharkfin: handle @%s already held", handle)
			}
		}
		return true
	}

	if logf != nil {
		switch {
		case isUnknownHandleCmd(stderr):
			logf("sharkfin: handle claim @%s skipped (CLI predates handles)", handle)
		case hasHTTPStatus(stderr, "404"):
			logf("sharkfin: handle claim @%s skipped (404 from daemon)", handle)
		case hasHTTPStatus(stderr, "403"):
			logf("sharkfin: handle claim @%s denied by policy (403); continuing", handle)
		default:
			logf("sharkfin: handle claim @%s failed (continuing fail-open): %v (%s)", handle, err, stderr)
		}
	}
	return false
}

// ReleaseHandle attempts a best-effort handle release on shutdown using a fresh
// bounded context so cancelled signal contexts do not abort the request.
func ReleaseHandle(sharkfinBin, handle string, logf func(string, ...any)) {
	if handle == "" {
		return
	}
	if sharkfinBin == "" {
		sharkfinBin = "sharkfin"
	}

	relCtx, cancel := context.WithTimeout(context.Background(), handleReleaseTimeout)
	defer cancel()

	res, stderr, err := runHandleCLI(relCtx, sharkfinBin, "release", handle)
	if err == nil {
		if logf != nil && res.Changed {
			logf("sharkfin: released handle @%s", handle)
		}
		return
	}

	if logf == nil {
		return
	}
	if hasHTTPStatus(stderr, "403") || hasHTTPStatus(stderr, "404") || isUnknownHandleCmd(stderr) {
		return
	}
	logf("sharkfin: handle release @%s error (ignoring on shutdown): %v (%s)", handle, err, stderr)
}

func runHandleCLI(ctx context.Context, sharkfinBin, action, handle string) (handleActionResponse, string, error) {
	cmd := exec.CommandContext(ctx, sharkfinBin, "handle", action, handle, "--format", "json")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	errText := strings.TrimSpace(stderr.String())
	if err != nil {
		return handleActionResponse{}, errText, fmt.Errorf("%s handle %s %s: %w", sharkfinBin, action, handle, err)
	}
	var parsed handleActionResponse
	if out := bytes.TrimSpace(stdout.Bytes()); len(out) > 0 {
		_ = json.Unmarshal(out, &parsed)
	}
	return parsed, errText, nil
}

func isUnknownHandleCmd(stderr string) bool {
	return strings.Contains(stderr, `unknown command "handle"`)
}

func hasHTTPStatus(stderr, code string) bool {
	return strings.Contains(stderr, "("+code+")") || strings.Contains(stderr, "status "+code)
}
