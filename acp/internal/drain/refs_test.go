// SPDX-License-Identifier: Apache-2.0

package drain

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func writeFile(t *testing.T, path, data string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
}

func TestScanRefsMissingDirs(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	auth, secrets := scanRefs(missing, missing)
	if auth == nil || secrets == nil || len(auth) != 0 || len(secrets) != 0 {
		t.Fatalf("missing dirs: auth=%#v secrets=%#v, want empty non-nil", auth, secrets)
	}
	auth, secrets = scanRefs("", "")
	if auth == nil || secrets == nil {
		t.Fatal("empty paths must give non-nil slices")
	}
}

func TestScanRefsFilters(t *testing.T) {
	root := t.TempDir()
	authDir, secretsDir := filepath.Join(root, "auth"), filepath.Join(root, "secrets")

	// Auth: dotfile-only dir, symlink to it, empty dir, dir with only an empty
	// file, dir with only a subdir, invalid names, a plain file.
	writeFile(t, filepath.Join(authDir, "claude", ".credentials.json"), "x", 0o600)
	writeFile(t, filepath.Join(authDir, "copilot", "github-token"), "x", 0o600)
	writeFile(t, filepath.Join(authDir, "codex", "auth.json"), "x", 0o600)
	if err := os.Symlink("claude", filepath.Join(authDir, "claude-personal")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("nowhere", filepath.Join(authDir, "broken")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(authDir, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(authDir, "zero", "auth.json"), "", 0o600)
	if err := os.MkdirAll(filepath.Join(authDir, "nested", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"Claude", ".hidden", "has space", "-dash"} {
		writeFile(t, filepath.Join(authDir, bad, "auth.json"), "x", 0o600)
	}
	writeFile(t, filepath.Join(authDir, "plainfile"), "x", 0o600)

	// Secrets: valid file, symlink to it, empty file, broken symlink,
	// subdirectory, invalid names.
	writeFile(t, filepath.Join(secretsDir, "openai-key"), "sk", 0o600)
	if err := os.Symlink("openai-key", filepath.Join(secretsDir, "openai.alias")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(secretsDir, "empty"), "", 0o600)
	if err := os.Symlink("nowhere", filepath.Join(secretsDir, "broken")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(secretsDir, "dir", "key"), "x", 0o600)
	for _, bad := range []string{"Key", ".key", "a key"} {
		writeFile(t, filepath.Join(secretsDir, bad), "x", 0o600)
	}

	auth, secrets := scanRefs(authDir, secretsDir)
	if want := []string{"claude", "claude-personal", "codex", "copilot"}; !reflect.DeepEqual(auth, want) {
		t.Errorf("auth_refs %v, want %v", auth, want)
	}
	if want := []string{"openai-key", "openai.alias"}; !reflect.DeepEqual(secrets, want) {
		t.Errorf("secret_refs %v, want %v", secrets, want)
	}
}

func TestScanRefsUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission bits do not apply to root")
	}
	root := t.TempDir()
	authDir, secretsDir := filepath.Join(root, "auth"), filepath.Join(root, "secrets")
	writeFile(t, filepath.Join(authDir, "locked", "auth.json"), "x", 0o600)
	writeFile(t, filepath.Join(authDir, "nofile", "auth.json"), "x", 0o000)
	writeFile(t, filepath.Join(secretsDir, "nokey"), "x", 0o000)
	if err := os.Chmod(filepath.Join(authDir, "locked"), 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(authDir, "locked"), 0o755) })
	auth, secrets := scanRefs(authDir, secretsDir)
	if len(auth) != 0 || len(secrets) != 0 {
		t.Fatalf("unreadable refs reported: auth=%v secrets=%v", auth, secrets)
	}

	// An unreadable root dir reports nothing and never fails.
	if err := os.Chmod(secretsDir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(secretsDir, 0o755) })
	if _, secrets := scanRefs(authDir, secretsDir); secrets == nil || len(secrets) != 0 {
		t.Fatalf("unreadable secrets dir: %#v", secrets)
	}
}

func TestStatusJSONRefsLive(t *testing.T) {
	root := t.TempDir()
	authDir, secretsDir := filepath.Join(root, "auth"), filepath.Join(root, "secrets")
	c := cli{env: map[string]string{"ADJUTANT_STATE_DIR": filepath.Join(root, "state")}}
	ctl := NewController(Options{AuthShareDir: authDir, SecretsDir: secretsDir})
	srv, err := Serve(SocketPath(func(k string) string { return c.env[k] }), ctl, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	// Before the agent is ready and with nothing mounted: both keys are left out,
	// which Hive reads as none mounted.
	code, out, errOut := c.run("--status", "--json")
	if code != 0 {
		t.Fatalf("code=%d err=%q", code, errOut)
	}
	if strings.Contains(out, "auth_refs") || strings.Contains(out, "secret_refs") {
		t.Fatalf("refs reported with nothing mounted: %s", out)
	}

	// Mounted after start: seen without a restart.
	writeFile(t, filepath.Join(authDir, "claude", ".credentials.json"), "x", 0o600)
	writeFile(t, filepath.Join(secretsDir, "openai-key"), "sk-secret-value", 0o600)
	_, out, _ = c.run("--status", "--json")
	if !strings.Contains(out, `"auth_refs":["claude"]`) || !strings.Contains(out, `"secret_refs":["openai-key"]`) {
		t.Fatalf("added refs not reported: %s", out)
	}
	if strings.Contains(out, "sk-secret-value") {
		t.Fatal("secret contents leaked into the status")
	}

	// Removed: gone again.
	if err := os.RemoveAll(filepath.Join(authDir, "claude")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(secretsDir, "openai-key")); err != nil {
		t.Fatal(err)
	}
	_, out, _ = c.run("--status", "--json")
	if strings.Contains(out, "auth_refs") || strings.Contains(out, "secret_refs") {
		t.Fatalf("removed refs still reported: %s", out)
	}
}

func TestOptionsDirDefaults(t *testing.T) {
	t.Setenv("ADJUTANT_AUTH_SHARE_DIR", "")
	t.Setenv("ADJUTANT_SECRETS_DIR", "")
	ctl := NewController(Options{})
	if ctl.opts.AuthShareDir != DefaultAuthShareDir || ctl.opts.SecretsDir != DefaultSecretsDir {
		t.Fatalf("defaults %q %q", ctl.opts.AuthShareDir, ctl.opts.SecretsDir)
	}
	t.Setenv("ADJUTANT_AUTH_SHARE_DIR", "/a")
	t.Setenv("ADJUTANT_SECRETS_DIR", "/s")
	ctl = NewController(Options{})
	if ctl.opts.AuthShareDir != "/a" || ctl.opts.SecretsDir != "/s" {
		t.Fatalf("env %q %q", ctl.opts.AuthShareDir, ctl.opts.SecretsDir)
	}
}
