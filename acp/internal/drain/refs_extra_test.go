// SPDX-License-Identifier: Apache-2.0

package drain

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestScanRefsUnion(t *testing.T) {
	root := t.TempDir()
	authDir, secretsDir := filepath.Join(root, "auth"), filepath.Join(root, "secrets")
	writeFile(t, filepath.Join(authDir, "work", "token"), "x", 0o600)
	writeFile(t, filepath.Join(secretsDir, "key"), "x", 0o600)
	var many []string
	for i := range maxExtraRefs + 50 {
		many = append(many, fmt.Sprintf("n%03d", i))
	}
	for name, c := range map[string]struct {
		auth, secrets         []string
		wantAuth, wantSecrets []string
	}{
		"nothing more": {nil, nil, []string{"work"}, []string{"key"}},
		"union, sorted, no duplicates": {
			[]string{"zeta", "work", "claude", "claude"}, []string{"key", "a.b_c-1"},
			[]string{"claude", "work", "zeta"}, []string{"a.b_c-1", "key"},
		},
		"invalid names": {
			[]string{"../x", "Upper", "has space", "", ".hidden", "a/b", "nl\n", "ok"}, []string{"..", "-dash"},
			[]string{"ok", "work"}, []string{"key"},
		},
		"too many": {many, nil, append(append([]string{}, many[:maxExtraRefs]...), "work"), []string{"key"}},
	} {
		ctl := NewController(Options{AuthShareDir: authDir, SecretsDir: secretsDir, ExtraScanRefs: func(a, s string) ([]string, []string) {
			if a != authDir || s != secretsDir {
				t.Errorf("scanned %q %q", a, s)
			}
			return c.auth, c.secrets
		}})
		auth, secrets := ctl.ScanRefs()
		if !reflect.DeepEqual(auth, c.wantAuth) || !reflect.DeepEqual(secrets, c.wantSecrets) {
			t.Errorf("%s: %v %v, want %v %v", name, auth, secrets, c.wantAuth, c.wantSecrets)
		}
	}
	missing := filepath.Join(root, "missing")
	ctl := NewController(Options{AuthShareDir: missing, SecretsDir: missing, ExtraScanRefs: func(string, string) ([]string, []string) { return nil, nil }})
	if auth, secrets := ctl.ScanRefs(); auth == nil || secrets == nil || len(auth)+len(secrets) != 0 {
		t.Errorf("nothing mounted: %#v %#v, want empty non-nil", auth, secrets)
	}
}

func TestRefsHelper(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "auth", "claude", ".credentials.json"), "the-secret", 0o600)
	writeFile(t, filepath.Join(root, "secrets", "key"), "the-secret", 0o600)
	missing := filepath.Join(root, "missing")
	for name, c := range map[string]struct {
		args []string
		euid int
		code int
		out  string
	}{
		"refs":         {[]string{filepath.Join(root, "auth"), filepath.Join(root, "secrets")}, 1000, 0, `{"auth_refs":["claude"],"secret_refs":["key"]}` + "\n"},
		"missing dirs": {[]string{missing, missing}, 1000, 0, `{"auth_refs":[],"secret_refs":[]}` + "\n"},
		"root":         {[]string{filepath.Join(root, "auth"), filepath.Join(root, "secrets")}, 0, 2, ""},
		"usage":        {[]string{missing}, 1000, 2, ""},
	} {
		var out, errOut bytes.Buffer
		if code := runRefsHelper(c.args, c.euid, &out, &errOut); code != c.code || out.String() != c.out {
			t.Errorf("%s: exit %d, %q, want %d, %q", name, code, out.String(), c.code, c.out)
		}
	}
}

// Two full lists of the longest names a file system allows fit in what the
// runner reads.
func TestRefsHelperOutputFits(t *testing.T) {
	root := t.TempDir()
	for i := range maxExtraRefs + 5 {
		name := fmt.Sprintf("%03d", i) + strings.Repeat("a", 252)
		writeFile(t, filepath.Join(root, "auth", name, "f"), "x", 0o600)
		writeFile(t, filepath.Join(root, "secrets", name), "x", 0o600)
	}
	var out, errOut bytes.Buffer
	if code := runRefsHelper([]string{filepath.Join(root, "auth"), filepath.Join(root, "secrets")}, 1000, &out, &errOut); code != 0 || out.Len() > maxHelperOutput {
		t.Fatalf("exit %d, %d bytes", code, out.Len())
	}
}

// A helper that fails in any way costs neither the runner's own refs nor the
// status answer, and is logged once.
func TestToolScanFailures(t *testing.T) {
	root := t.TempDir()
	authDir := filepath.Join(root, "auth")
	writeFile(t, filepath.Join(authDir, "work", "token"), "x", 0o600)
	for name, c := range map[string]struct {
		script string
		want   []string
		logs   int
	}{
		"works":    {`echo '{"auth_refs":["claude"],"secret_refs":[]}'`, []string{"claude", "work"}, 0},
		"fails":    {`echo '{"auth_refs":["claude"]}'; exit 1`, []string{"work"}, 1},
		"not JSON": {`echo some-output`, []string{"work"}, 1},
		"too much": {`head -c 100000 /dev/zero | tr '\0' ' '; echo '{"auth_refs":["claude"]}'`, []string{"work"}, 1},
		"hangs":    {`exec sleep 60`, []string{"work"}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var logs []string
			scan := ToolScan(func(ctx context.Context, args ...string) *exec.Cmd {
				if len(args) != 3 || args[0] != RefsHelperArg || args[1] != authDir {
					t.Errorf("args %q", args)
				}
				return exec.CommandContext(ctx, "/bin/sh", "-c", c.script)
			}, func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) })
			ctl := NewController(Options{AuthShareDir: authDir, SecretsDir: filepath.Join(root, "none"), ExtraScanRefs: scan})
			for range 2 {
				start := time.Now()
				auth, secrets := ctl.ScanRefs()
				if !reflect.DeepEqual(auth, c.want) || secrets == nil || len(secrets) != 0 {
					t.Errorf("refs %v %#v, want %v", auth, secrets, c.want)
				}
				if d := time.Since(start); d >= ioTimeout {
					t.Errorf("took %s, the control exchange ends after %s", d, ioTimeout)
				}
			}
			if len(logs) != c.logs || strings.Contains(strings.Join(logs, ""), "some-output") {
				t.Errorf("logs %q, want %d", logs, c.logs)
			}
		})
	}
}

func TestRunHelperIgnoresOtherArgs(t *testing.T) {
	RunHelper([]string{os.Args[0]})
	RunHelper([]string{os.Args[0], "drain", "--status"})
}
