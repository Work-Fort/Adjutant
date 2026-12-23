// SPDX-License-Identifier: Apache-2.0

package privdrop

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// ThreadStatus is the part of /proc/<pid>/task/<tid>/status the self-check
// reads.
type ThreadStatus struct {
	UIDs, GIDs                     [4]int
	Groups                         []int
	CapInh, CapPrm, CapEff, CapBnd uint64
	CapAmb                         uint64
	NoNewPrivs                     int
	seen                           map[string]bool
}

var requiredFields = []string{"Uid", "Gid", "Groups", "CapInh", "CapPrm", "CapEff", "CapBnd", "CapAmb", "NoNewPrivs"}

// ParseStatus parses a proc status file. A missing or malformed field is an
// error, so the self-check can never pass on a status it did not understand.
func ParseStatus(r io.Reader) (ThreadStatus, error) {
	st := ThreadStatus{seen: map[string]bool{}}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		key, val, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		val = strings.TrimSpace(val)
		var err error
		switch key {
		case "Uid":
			st.UIDs, err = parseIDs(val)
		case "Gid":
			st.GIDs, err = parseIDs(val)
		case "Groups":
			for _, f := range strings.Fields(val) {
				var g int
				if g, err = strconv.Atoi(f); err != nil {
					break
				}
				st.Groups = append(st.Groups, g)
			}
		case "CapInh":
			st.CapInh, err = strconv.ParseUint(val, 16, 64)
		case "CapPrm":
			st.CapPrm, err = strconv.ParseUint(val, 16, 64)
		case "CapEff":
			st.CapEff, err = strconv.ParseUint(val, 16, 64)
		case "CapBnd":
			st.CapBnd, err = strconv.ParseUint(val, 16, 64)
		case "CapAmb":
			st.CapAmb, err = strconv.ParseUint(val, 16, 64)
		case "NoNewPrivs":
			st.NoNewPrivs, err = strconv.Atoi(val)
		default:
			continue
		}
		if err != nil {
			return st, fmt.Errorf("status field %s: %w", key, err)
		}
		st.seen[key] = true
	}
	if err := sc.Err(); err != nil {
		return st, err
	}
	for _, k := range requiredFields {
		if !st.seen[k] {
			return st, fmt.Errorf("status field %s missing", k)
		}
	}
	return st, nil
}

func parseIDs(val string) ([4]int, error) {
	var ids [4]int
	f := strings.Fields(val)
	if len(f) != 4 {
		return ids, fmt.Errorf("want 4 ids, got %d", len(f))
	}
	for i, s := range f {
		n, err := strconv.Atoi(s)
		if err != nil {
			return ids, err
		}
		ids[i] = n
	}
	return ids, nil
}

// Check reports the first way st differs from the dropped state: all UIDs and
// GIDs equal uid and gid, no supplementary groups, CapEff = CapPrm = CapBnd =
// KeptMask, CapAmb and CapInh empty, NoNewPrivs 1.
func (st ThreadStatus) Check(uid, gid int) error {
	for _, id := range st.UIDs {
		if id != uid {
			return fmt.Errorf("uid %v, want %d", st.UIDs, uid)
		}
	}
	for _, id := range st.GIDs {
		if id != gid {
			return fmt.Errorf("gid %v, want %d", st.GIDs, gid)
		}
	}
	if len(st.Groups) != 0 {
		return fmt.Errorf("supplementary groups %v", st.Groups)
	}
	for name, v := range map[string]uint64{"CapEff": st.CapEff, "CapPrm": st.CapPrm, "CapBnd": st.CapBnd} {
		if v != KeptMask {
			return fmt.Errorf("%s %016x, want %016x", name, v, KeptMask)
		}
	}
	if st.CapAmb != 0 || st.CapInh != 0 {
		return fmt.Errorf("CapAmb %016x CapInh %016x, want empty", st.CapAmb, st.CapInh)
	}
	if st.NoNewPrivs != 1 {
		return fmt.Errorf("NoNewPrivs %d, want 1", st.NoNewPrivs)
	}
	return nil
}

// SelfCheck checks every thread under taskDir (/proc/self/task). No thread or
// any thread off the dropped state fails.
func SelfCheck(taskDir string, uid, gid int) error {
	entries, err := os.ReadDir(taskDir)
	if err != nil {
		return fmt.Errorf("self-check: %w", err)
	}
	n := 0
	for _, e := range entries {
		f, err := os.Open(filepath.Join(taskDir, e.Name(), "status"))
		if err != nil {
			if os.IsNotExist(err) {
				continue // the thread exited
			}
			return fmt.Errorf("self-check: %w", err)
		}
		st, err := ParseStatus(f)
		f.Close()
		if err != nil {
			return fmt.Errorf("self-check thread %s: %w", e.Name(), err)
		}
		if err := st.Check(uid, gid); err != nil {
			return fmt.Errorf("self-check thread %s: %w", e.Name(), err)
		}
		n++
	}
	if n == 0 {
		return fmt.Errorf("self-check: no threads under %s", taskDir)
	}
	return nil
}
