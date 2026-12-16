// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"io"
	"runtime/debug"
)

// version is the release, set with -ldflags "-X main.version=...".
var version string

// adjutantVersion returns the release, else the commit of a build in a git
// checkout, else "".
func adjutantVersion() string {
	if version != "" {
		return version
	}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	commit, dirty := "", ""
	for _, s := range info.Settings {
		switch {
		case s.Key == "vcs.revision":
			commit = s.Value[:min(len(s.Value), 12)]
		case s.Key == "vcs.modified" && s.Value == "true":
			dirty = "-dirty"
		}
	}
	if commit == "" {
		return ""
	}
	return commit + dirty
}

// isVersionCommand reports whether args (without the program name) ask for
// the version: `adjutant version` or `--version`.
func isVersionCommand(args []string) bool {
	return len(args) == 1 && (args[0] == "version" || args[0] == "--version" || args[0] == "-version")
}

// printVersion writes the release, the same string as adjutant_version in
// Sharkfin, or "unknown" for a build without one.
func printVersion(w io.Writer) {
	v := adjutantVersion()
	if v == "" {
		v = "unknown"
	}
	fmt.Fprintln(w, v)
}
