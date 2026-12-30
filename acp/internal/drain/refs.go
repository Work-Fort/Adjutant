// SPDX-License-Identifier: Apache-2.0

package drain

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// Default mount points of the credential shares, used when Options leaves
// them empty and the environment does not name them.
const (
	DefaultAuthShareDir = "/run/workfort-auth"
	DefaultSecretsDir   = "/run/secrets"
)

// refName is the allowlist for reported ref names, the same contract as the
// Hive credential_ref.
var refName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// dirOrEnv returns dir, else the environment variable key, else def.
func dirOrEnv(dir, key, def string) string {
	if dir = strings.TrimSpace(dir); dir != "" {
		return dir
	}
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

// RefsHelperArg is argv[1] of the runner binary when it lists the credential
// refs the tool user can read: `<exe> __adjutant-scan-refs <auth-dir> <secrets-dir>`.
const RefsHelperArg = "__adjutant-scan-refs"

const (
	// maxExtraRefs bounds each list taken from Options.ExtraScanRefs. Two full
	// lists of the longest file names fit in maxHelperOutput.
	maxExtraRefs    = 100
	maxHelperOutput = 64 << 10
	// helperTimeout must stay below ioTimeout: a hanging helper must not cost
	// the status answer.
	helperTimeout = 2 * time.Second
)

// ScanRefs lists the credential refs mounted right now that the runner (see
// scanRefs) or, through Options.ExtraScanRefs, the tool user can read. It never
// fails: missing or unreadable directories report no refs.
func (c *Controller) ScanRefs() (authRefs, secretRefs []string) {
	authDir, secretsDir := c.opts.AuthShareDir, c.opts.SecretsDir
	if c.opts.ExtraScanRefs == nil {
		return scanRefs(authDir, secretsDir)
	}
	// Both at once: the two scans share the time limit of one control exchange.
	var extraAuth, extraSecrets []string
	done := make(chan struct{})
	go func() {
		defer close(done)
		extraAuth, extraSecrets = c.opts.ExtraScanRefs(authDir, secretsDir)
	}()
	authRefs, secretRefs = scanRefs(authDir, secretsDir)
	<-done
	return mergeRefs(authRefs, extraAuth), mergeRefs(secretRefs, extraSecrets)
}

// mergeRefs adds at most maxExtraRefs valid names of extra to refs. The result
// is sorted, without duplicates and, like refs, never nil.
func mergeRefs(refs, extra []string) []string {
	added := 0
	for _, name := range extra {
		if added == maxExtraRefs {
			break
		}
		if refName.MatchString(name) {
			refs = append(refs, name)
			added++
		}
	}
	sort.Strings(refs)
	return slices.Compact(refs)
}

// helperRefs is what the helper prints: names only, never file contents.
type helperRefs struct {
	AuthRefs   []string `json:"auth_refs"`
	SecretRefs []string `json:"secret_refs"`
}

// RunHelper lists the refs the current user can read and exits when args[1]
// (os.Args) is RefsHelperArg; otherwise it returns at once. It is started
// through ToolScan as the tool user and refuses to run as root.
func RunHelper(args []string) {
	if len(args) > 1 && args[1] == RefsHelperArg {
		os.Exit(runRefsHelper(args[2:], os.Geteuid(), os.Stdout, os.Stderr))
	}
}

func runRefsHelper(args []string, euid int, stdout, stderr io.Writer) int {
	if euid == 0 {
		fmt.Fprintln(stderr, "helpers do not run as root")
		return 2
	}
	if len(args) != 2 {
		fmt.Fprintln(stderr, "usage: <auth-dir> <secrets-dir>")
		return 2
	}
	auth, secrets := ScanRefsDirs(args[0], args[1])
	out := helperRefs{AuthRefs: auth[:min(len(auth), maxExtraRefs)], SecretRefs: secrets[:min(len(secrets), maxExtraRefs)]}
	if err := json.NewEncoder(stdout).Encode(out); err != nil {
		return 1
	}
	return 0
}

// ToolScan returns an Options.ExtraScanRefs that runs the helper through start,
// which must start the runner binary as the tool user with the given arguments.
// If the helper fails, takes too long or prints anything but its JSON, there are
// no extra refs; only the first failure is logged.
func ToolScan(start func(ctx context.Context, args ...string) *exec.Cmd, logf func(string, ...any)) func(authDir, secretsDir string) (authRefs, secretRefs []string) {
	var logOnce sync.Once
	return func(authDir, secretsDir string) ([]string, []string) {
		refs, err := runToolScan(start, authDir, secretsDir)
		if err != nil {
			logOnce.Do(func() {
				logf("credential refs of the tool user are missing from the drain status: %v", err)
			})
			return nil, nil
		}
		return refs.AuthRefs, refs.SecretRefs
	}
}

func runToolScan(start func(ctx context.Context, args ...string) *exec.Cmd, authDir, secretsDir string) (refs helperRefs, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), helperTimeout)
	defer cancel()
	cmd := start(ctx, RefsHelperArg, authDir, secretsDir)
	out := &limitedBuffer{left: maxHelperOutput}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, out, io.Discard
	cmd.WaitDelay = 250 * time.Millisecond
	if err := cmd.Run(); err != nil {
		return refs, fmt.Errorf("run the helper: %w", err)
	}
	if err := json.Unmarshal(out.buf.Bytes(), &refs); err != nil {
		// Not the error itself: it can quote the output.
		return helperRefs{}, errors.New("the helper's output is not valid")
	}
	return refs, nil
}

// limitedBuffer refuses output beyond its limit, which fails the command.
type limitedBuffer struct {
	buf  bytes.Buffer
	left int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if len(p) > b.left {
		return 0, errors.New("too much output")
	}
	b.left -= len(p)
	return b.buf.Write(p)
}

// ScanRefsDirs lists the refs under authDir and secretsDir that the current
// user can read (see scanRefs).
func ScanRefsDirs(authDir, secretsDir string) (authRefs, secretRefs []string) {
	return scanRefs(authDir, secretsDir)
}

// scanRefs returns the names, never the contents, of the usable credential
// refs: auth_refs are directories under authDir holding at least one readable
// non-empty file (dotfiles included), secret_refs are readable non-empty files
// under secretsDir. Symlinks are followed, names outside the allowlist are
// skipped, and both results are sorted and never nil.
func scanRefs(authDir, secretsDir string) (authRefs, secretRefs []string) {
	authRefs, secretRefs = []string{}, []string{}
	for _, name := range refNames(authDir) {
		if usableAuthDir(filepath.Join(authDir, name)) {
			authRefs = append(authRefs, name)
		}
	}
	for _, name := range refNames(secretsDir) {
		if usableFile(filepath.Join(secretsDir, name)) {
			secretRefs = append(secretRefs, name)
		}
	}
	sort.Strings(authRefs)
	sort.Strings(secretRefs)
	return authRefs, secretRefs
}

// refNames returns the allowlisted entry names directly under dir.
func refNames(dir string) []string {
	if dir == "" {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if refName.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	return names
}

// usableAuthDir reports whether path (symlinks followed) is a readable
// directory with at least one usable file directly in it.
func usableAuthDir(path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return false
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if usableFile(filepath.Join(path, e.Name())) {
			return true
		}
	}
	return false
}

// usableFile reports whether path (symlinks followed) is a non-empty regular
// file that can be opened. It reads no bytes.
func usableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
}
