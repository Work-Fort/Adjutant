// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/Work-Fort/Adjutant/acp/internal/config"
	"github.com/Work-Fort/Adjutant/acp/internal/toolfs"
)

// isolatedTranscriptEnv is Flow's statement that the runner's transcript state
// is mounted for this worker run alone.
const isolatedTranscriptEnv = "FLOW_ISOLATED_TRANSCRIPT_STATE"

// deviceOf returns the filesystem device of path; tests replace it.
var deviceOf = func(_ string, info fs.FileInfo) (uint64, error) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, errors.New("no device number")
	}
	return uint64(st.Dev), nil
}

// singleRun reports whether every transcript that allot-push will find is from
// this Flow worker run: Flow says that the state is this run's alone, and both
// folders allot-push scans are still empty. Call it before anything writes to
// the agent's folders. Any doubt is a no; nothing is ever changed.
func singleRun(cfg config.Config, getenv func(string) string, logf func(string, ...any)) bool {
	if strings.TrimSpace(getenv("FLOW_WORKER_RUN_ID")) == "" || getenv(isolatedTranscriptEnv) != "1" {
		return false
	}
	for _, r := range []struct {
		root string
		sub  []string
	}{
		{cfg.ClaudeConfigDir, []string{"projects"}},
		{cfg.GeminiDir, []string{"antigravity-cli", "brain"}},
	} {
		if _, err := freshRootOp.Do(freshRootRequest{StateDir: agentStateDir(cfg), AuthShareDir: cfg.AuthShareDir, Root: r.root, Sub: r.sub}); err != nil {
			logf("adjutant-acp: transcripts are not marked as of this run only: %v", err)
			return false
		}
	}
	return true
}

type freshRootRequest struct {
	StateDir, AuthShareDir, Root string
	Sub                          []string
}

// freshRootOp looks into the agent's folders, so it runs as the tool user.
var freshRootOp = toolfs.NewOp("transcripts.fresh", func(r freshRootRequest) (bool, error) {
	err := checkFreshRoot(config.Config{StateDir: r.StateDir, AuthShareDir: r.AuthShareDir}, r.Root, r.Sub...)
	return err == nil, err
})

// checkFreshRoot returns an error unless root/sub... is missing or an empty
// folder, reached without symlinks, outside the shared credentials and without
// another filesystem mounted at or below root.
func checkFreshRoot(cfg config.Config, root string, sub ...string) error {
	// The agent may resolve a relative path elsewhere, and cleaning ".." could
	// hide a symlink.
	if !filepath.IsAbs(root) || slices.Contains(strings.Split(root, "/"), "..") {
		return fmt.Errorf("%q is not a plain absolute path", root)
	}
	root = filepath.Clean(root)
	leaf := filepath.Join(append([]string{root}, sub...)...)

	// Every component up to "/", so that no symlink is left to resolve below.
	for p := leaf; ; p = filepath.Dir(p) {
		parent := filepath.Dir(p)
		info, err := os.Lstat(p)
		switch {
		case errors.Is(err, os.ErrNotExist):
		case err != nil:
			return err
		case !info.IsDir(): // also a symlink
			return fmt.Errorf("%s is a symlink or not a folder", p)
		case p != parent && (within(p, root) || (within(p, cfg.StateDir) && p != filepath.Clean(cfg.StateDir))):
			if err := sameDevice(p, info, parent); err != nil {
				return err
			}
		}
		if p == parent {
			break
		}
	}

	if share := cfg.AuthShareDir; share != "" {
		resolved, err := filepath.EvalSymlinks(share)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if within(leaf, share) || (err == nil && within(leaf, resolved)) {
			return fmt.Errorf("%s is in the shared credentials folder", leaf)
		}
	}

	entries, err := os.ReadDir(leaf)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(entries) > 0 {
		return fmt.Errorf("%s is not empty", leaf)
	}
	return nil
}

// sameDevice returns an error if path is on another filesystem than parent.
func sameDevice(path string, info fs.FileInfo, parent string) error {
	parentInfo, err := os.Lstat(parent)
	if err != nil {
		return err
	}
	dev, err := deviceOf(path, info)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	parentDev, err := deviceOf(parent, parentInfo)
	if err != nil {
		return fmt.Errorf("%s: %w", parent, err)
	}
	if dev != parentDev {
		return fmt.Errorf("%s is a mount of its own", path)
	}
	return nil
}
