// SPDX-License-Identifier: Apache-2.0

package guard

import "path"

// Programs returns the base names of the programs that the simple commands of a
// shell script run. Text in heredocs, quotes and comments does not count.
func Programs(command string) []string {
	var out []string
	for _, words := range simpleCommands(stripHeredocs(command)) {
		if i := programIndex(words); i >= 0 && i < len(words) {
			out = append(out, path.Base(words[i].text))
		}
	}
	return out
}
