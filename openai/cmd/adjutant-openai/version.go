// SPDX-License-Identifier: Apache-2.0

package main

import "runtime/debug"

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
