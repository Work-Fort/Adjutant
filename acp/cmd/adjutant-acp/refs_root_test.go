// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/acp/internal/drain"
	"github.com/Work-Fort/Adjutant/acp/internal/privdrop"
	"github.com/Work-Fort/Adjutant/acp/internal/spawn"
)

const rootRefsChildEnv = "ADJUTANT_ROOT_REFS_CHILD"

// TestRootStartScansBothUsersRefs drops to 999:999 for real: the drain status
// names the credential refs of the runner and those only the tool user can
// read, and neither can read the other's. It changes /var/lib/adjutant, so it
// runs only as root with ADJUTANT_ROOT_TEST=1, on a disposable machine.
func TestRootStartScansBothUsersRefs(t *testing.T) {
	if dir := os.Getenv(rootRefsChildEnv); dir != "" {
		rootRefsChild(t, dir)
		return
	}
	if os.Geteuid() != 0 || os.Getenv("ADJUTANT_ROOT_TEST") != "1" {
		t.Skip("needs root and ADJUTANT_ROOT_TEST=1 on a disposable machine")
	}
	dir, err := os.MkdirTemp("/tmp", "adjutant-root-refs-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	const shareUID = 953 // owns the credential shares on cluster VMs
	for _, c := range []struct {
		path     string
		uid, gid int
		mode     os.FileMode
		data     string // "" for a folder
	}{
		{"auth", 0, 0, 0o755, ""},
		{"secrets", 0, 0, 0o755, ""},
		{"state", spawn.ToolUID, spawn.ToolGID, 0o700, ""},
		{"auth/runner", privdrop.RunnerUID, privdrop.RunnerGID, 0o500, ""},
		{"auth/runner/token", privdrop.RunnerUID, privdrop.RunnerGID, 0o400, "runner"},
		{"auth/tool", spawn.ToolUID, spawn.ToolGID, 0o500, ""},
		{"auth/tool/token", spawn.ToolUID, spawn.ToolGID, 0o400, "tool"},
		{"auth/empty", spawn.ToolUID, spawn.ToolGID, 0o500, ""},
		{"auth/share-runner", shareUID, privdrop.RunnerGID, 0o750 | os.ModeSetgid, ""},
		{"auth/share-runner/token", shareUID, privdrop.RunnerGID, 0o640, "runner"},
		{"auth/share-tool", shareUID, spawn.ToolGID, 0o750 | os.ModeSetgid, ""},
		{"auth/share-tool/token", shareUID, spawn.ToolGID, 0o640, "tool"},
		{"secrets/runner-key", privdrop.RunnerUID, privdrop.RunnerGID, 0o400, "runner"},
		{"secrets/tool-key", spawn.ToolUID, spawn.ToolGID, 0o400, "tool"},
	} {
		path := filepath.Join(dir, c.path)
		if c.data == "" {
			err = os.Mkdir(path, 0o700)
		} else {
			err = os.WriteFile(path, []byte(c.data), 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chown(path, c.uid, c.gid); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, c.mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestRootStartScansBothUsersRefs$", "-test.v")
	cmd.Env = append(os.Environ(), rootRefsChildEnv+"="+dir, "ADJUTANT_STATE_DIR="+filepath.Join(dir, "state"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("child: %v\n%s", err, out)
	}
	t.Logf("%s", out)

	// The helper itself does not run as root.
	cmd = exec.Command(os.Args[0], drain.RefsHelperArg, filepath.Join(dir, "auth"), filepath.Join(dir, "secrets"))
	cmd.Env = append(os.Environ(), runMainEnv+"=adjutant-acp")
	if out, _ := cmd.CombinedOutput(); cmd.ProcessState.ExitCode() != 2 || strings.Contains(string(out), "auth_refs") {
		t.Errorf("helper as root: exit %d\n%s", cmd.ProcessState.ExitCode(), out)
	}
}

func rootRefsChild(t *testing.T, dir string) {
	// main sets this up before the drop; TestMain replaced the state folder.
	t.Setenv("ADJUTANT_STATE_DIR", filepath.Join(dir, "state"))
	setupIsolation()
	if !isolation.Dropped || isolation.Err != nil || os.Geteuid() != privdrop.RunnerUID {
		t.Fatalf("not dropped: %+v, uid %d", isolation, os.Geteuid())
	}
	authDir, secretsDir := filepath.Join(dir, "auth"), filepath.Join(dir, "secrets")
	opts := drain.Options{AuthShareDir: authDir, SecretsDir: secretsDir}
	auth, secrets := drain.NewController(opts).ScanRefs()
	if !reflect.DeepEqual(auth, []string{"runner", "share-runner"}) || !reflect.DeepEqual(secrets, []string{"runner-key"}) {
		t.Errorf("the runner alone sees %v %v", auth, secrets)
	}
	opts.ExtraScanRefs = extraScanRefs(t.Logf)
	auth, secrets = drain.NewController(opts).ScanRefs()
	if !reflect.DeepEqual(auth, []string{"runner", "share-runner", "share-tool", "tool"}) || !reflect.DeepEqual(secrets, []string{"runner-key", "tool-key"}) {
		t.Errorf("both users see %v %v", auth, secrets)
	}
	for name, ok := range map[string]bool{"tool": true, "share-tool": true, "runner": false, "share-runner": false} {
		path := filepath.Join(authDir, name, "token")
		out, err := spawn.Tool(t.Context(), "/bin/cat", []string{path}, spawn.Options{Dir: "/"}).CombinedOutput()
		if ok && (err != nil || string(out) != "tool") {
			t.Errorf("the tool user reads %s: %s, %v", name, out, err)
		}
		if !ok && (err == nil || !strings.Contains(string(out), "Permission denied")) {
			t.Errorf("the tool user reads %s: %s, %v, want permission denied", name, out, err)
		}
	}
}

// Without a completed drop there is no second user to ask.
func TestExtraScanRefsOnlyAfterDrop(t *testing.T) {
	saved, savedExe := isolation, selfExe
	t.Cleanup(func() { isolation, selfExe = saved, savedExe })
	for _, c := range []struct {
		iso  privdrop.Result
		exe  string
		want bool
	}{
		{privdrop.Result{}, "/x", false},
		{privdrop.Result{Dropped: true, Err: os.ErrInvalid}, "/x", false},
		{privdrop.Result{Dropped: true}, "", false},
		{privdrop.Result{Dropped: true}, "/x", true},
	} {
		isolation, selfExe = c.iso, c.exe
		if got := extraScanRefs(t.Logf) != nil; got != c.want {
			t.Errorf("%+v %q: %v", c.iso, c.exe, got)
		}
	}
}
