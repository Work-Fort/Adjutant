// SPDX-License-Identifier: Apache-2.0

package login

import (
	"os"
	"os/exec"
	"path/filepath"
)

// Find looks up a login program each time it is needed: the explicit path,
// then <toolsDir>/bin/<name>, then PATH. An explicit path is never replaced
// by another program: if it is not usable, Find fails.
func Find(explicit, toolsDir, name string) (string, error) {
	if explicit != "" {
		if filepath.Base(explicit) == explicit {
			// A bare name is looked up in PATH only, never in the current folder.
			if p, err := exec.LookPath(explicit); err == nil {
				if abs, err := filepath.Abs(p); err == nil {
					return abs, nil
				}
			}
			return "", ErrProgramMissing
		}
		if p, ok := usable(explicit); ok {
			return p, nil
		}
		return "", ErrProgramMissing
	}
	if toolsDir != "" {
		if p, ok := usable(filepath.Join(toolsDir, "bin", name)); ok {
			return p, nil
		}
	}
	if p, err := exec.LookPath(name); err == nil {
		if abs, err := filepath.Abs(p); err == nil {
			return abs, nil
		}
	}
	return "", ErrProgramMissing
}

func usable(p string) (string, bool) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", false
	}
	st, err := os.Stat(abs)
	if err != nil || st.IsDir() || st.Mode()&0o111 == 0 {
		return "", false
	}
	return abs, true
}
