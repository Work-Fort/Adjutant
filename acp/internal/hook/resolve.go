// SPDX-License-Identifier: Apache-2.0

package hook

import (
	"os"
	"path/filepath"
	"strings"
)

// AllotPushPath returns the tools-volume path of the allot-push binary.
func AllotPushPath(toolsDir string) string {
	return filepath.Join(toolsDir, "bin", "allot-push")
}

// ResolvePromptDoneHook applies ADJUTANT_PROMPT_DONE_HOOK precedence:
//
//  1. "off" / "none" / "disabled" / "0" / "false" -> disabled ("").
//  2. "auto" -> <toolsDir>/bin/allot-push (even if not yet staged; a missing
//     binary is logged fail-open per turn).
//  3. any other non-empty value -> used verbatim as the hook executable.
//  4. unset/empty -> <toolsDir>/bin/allot-push only when ALLOT_HUB_URL is set
//     AND that binary already exists; otherwise disabled.
func ResolvePromptDoneHook(raw, allotHubURL, toolsDir string) string {
	raw = strings.TrimSpace(raw)
	switch strings.ToLower(raw) {
	case "off", "none", "disabled", "0", "false":
		return ""
	case "auto":
		return AllotPushPath(toolsDir)
	case "":
		if strings.TrimSpace(allotHubURL) == "" {
			return ""
		}
		candidate := AllotPushPath(toolsDir)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
		return ""
	default:
		return raw
	}
}
