// SPDX-License-Identifier: Apache-2.0

package main

import (
	"strings"
)

// vsockBaseURLEnv are the base URL variables a trusted launcher could point at
// a vsock:// endpoint. Only a standalone adjutant-native --prompt-file run may
// use the vsock transport; adjutant-acp refuses it in every mode.
var vsockBaseURLEnv = []string{
	"ADJUTANT_OPENAI_BASE_URL",
	"ADJUTANT_NATIVE_BASE_URL",
	"ADJUTANT_ANTHROPIC_BASE_URL",
	"ADJUTANT_GOOGLE_BASE_URL",
}

// vsockBaseURLSet returns the first base URL variable whose value uses the
// vsock: scheme (any case, surrounding spaces ignored), or "".
func vsockBaseURLSet(getenv func(string) string) string {
	for _, name := range vsockBaseURLEnv {
		scheme, _, ok := strings.Cut(strings.TrimSpace(getenv(name)), ":")
		if ok && strings.EqualFold(strings.TrimSpace(scheme), "vsock") {
			return name
		}
	}
	return ""
}
