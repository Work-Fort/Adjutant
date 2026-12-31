// SPDX-License-Identifier: Apache-2.0

package privdrop

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Work-Fort/Adjutant/native/internal/statefile"
)

// MaxMigrateBytes caps every migrated file.
const MaxMigrateBytes = 1 << 20

// MigratedMarker in the runner's state folder says that the old state was
// handled. A file the runner has removed since (no messages are waiting any
// more) must not come back from there.
const MigratedMarker = ".migrated"

// keepRules are the old state files carried over, each with its validator
// (design §5: validated cron schedules and statefile values). Everything else
// — the trace queue, drain, handoff and wrapup markers, cached credentials and
// any unknown file — is discarded: the rule is default-deny.
var keepRules = map[string]func([]byte) bool{
	"cron.json":                     validJSON,
	"hold.json":                     validJSON,
	"retry-messages.json":           validJSON,
	"pending-messages.json":         validJSON,
	"pending-steers.json":           validJSON,
	"sharkfin-sender-metadata.json": validJSON,
	"sharkfin-watch.state":          regexp.MustCompile(`^\s*[0-9]{1,20}(?:\r?\nlast_reaction_id=[0-9]{1,20})?\s*$`).Match,
}

func validJSON(b []byte) bool {
	var v any
	return json.Unmarshal(b, &v) == nil && v != nil
}

// Keep reports whether an old state file named name with content data is
// carried over.
func Keep(name string, data []byte) bool {
	valid, ok := keepRules[name]
	return ok && len(data) <= MaxMigrateBytes && valid(data)
}

// Migrate moves old state into dst. read must be a spawn.Tool reader (as UID
// 1000, O_NOFOLLOW, regular files only, size cap), so the runner never opens a
// file a tool can write. Only files on the keep list are read at all; a file
// already present in dst is never overwritten. It returns the names kept.
func Migrate(read func(name string, max int64) ([]byte, error), dst string) ([]string, error) {
	var kept []string
	for name := range keepRules {
		target := filepath.Join(dst, name)
		if _, err := os.Lstat(target); err == nil {
			continue
		}
		data, err := read(name, MaxMigrateBytes)
		if err != nil || !Keep(name, data) {
			continue
		}
		if err := os.WriteFile(target, data, 0o600); err != nil {
			return kept, fmt.Errorf("migrate %s: %w", name, err)
		}
		kept = append(kept, name)
	}
	return kept, nil
}

// MigrateOnce runs Migrate unless dst already holds runner state, and records
// that in MigratedMarker so that later starts do not read the old state again.
// State without the marker is from a version that did not write it: that version
// migrated already, so only the marker is added. It returns the names kept and
// whether Migrate ran. After an error the marker is missing.
func MigrateOnce(read func(name string, max int64) ([]byte, error), dst string) ([]string, bool, error) {
	marker := filepath.Join(dst, MigratedMarker)
	if _, err := os.Lstat(marker); err == nil {
		return nil, false, nil
	}
	used, err := hasState(dst)
	if err != nil {
		return nil, false, err
	}
	var kept []string
	if !used {
		if kept, err = Migrate(read, dst); err != nil {
			return kept, true, err
		}
	}
	if err := statefile.Write(marker, nil); err != nil {
		return kept, !used, fmt.Errorf("record the migration: %w", err)
	}
	return kept, !used, nil
}

// hasState reports whether dir holds a state file: a regular file that is not
// hidden. Folders (run, lost+found) do not count.
func hasState(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		if e.Type().IsRegular() && !strings.HasPrefix(e.Name(), ".") {
			return true, nil
		}
	}
	return false, nil
}
