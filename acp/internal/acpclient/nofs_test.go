// SPDX-License-Identifier: Apache-2.0

package acpclient

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The runner advertises no fs and no terminal capability, also when a caller
// passes them, and answers fs/* and terminal/* requests with method-not-found
// without reading the file the agent names (wi_b3fc4cb1 §4).
func TestNoFileWorkForTheAgent(t *testing.T) {
	for name, caps := range map[string]map[string]any{
		"async":     AsyncTaskCapabilities(true),
		"none":      nil,
		"requested": {"fs": map[string]any{"readTextFile": true, "writeTextFile": true}, "terminal": true},
	} {
		if _, ok := caps["fs"]; ok && name != "requested" {
			t.Fatalf("%s: capabilities advertise fs: %v", name, caps)
		}
		if _, ok := caps["terminal"]; ok && name != "requested" {
			t.Fatalf("%s: capabilities advertise terminal: %v", name, caps)
		}
		t.Run(name, func(t *testing.T) { checkNoFileWork(t, caps) })
	}
}

func checkNoFileWork(t *testing.T, caps map[string]any) {
	dir := t.TempDir()
	secret := filepath.Join(dir, "secret")
	if err := os.WriteFile(secret, []byte("MARKER-not-for-the-agent"), 0o600); err != nil {
		t.Fatal(err)
	}
	initOut := filepath.Join(dir, "init")
	replies := filepath.Join(dir, "replies")
	script := `#!/bin/sh
read -r line
printf '%s\n' "$line" > ` + initOut + `
id=$(printf '%s' "$line" | sed -n 's/.*"id":\([^,}]*\).*/\1/p')
printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id"
printf '{"jsonrpc":"2.0","id":"fs1","method":"fs/read_text_file","params":{"sessionId":"s","path":"` + secret + `"}}\n'
printf '{"jsonrpc":"2.0","id":"fs2","method":"fs/write_text_file","params":{"sessionId":"s","path":"` + secret + `","content":"x"}}\n'
printf '{"jsonrpc":"2.0","id":"t1","method":"terminal/create","params":{"sessionId":"s","command":"cat","args":["` + secret + `"]}}\n'
read -r r1; read -r r2; read -r r3
printf '%s\n%s\n%s\n' "$r1" "$r2" "$r3" > ` + replies + `.tmp && mv ` + replies + `.tmp ` + replies + `
sleep 10
`
	fake := filepath.Join(dir, "fake-acp")
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	c, err := StartForCheck(fake, nil, dir, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Initialize(ctx, caps); err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	var init struct {
		Params struct {
			ClientCapabilities map[string]any `json:"clientCapabilities"`
		} `json:"params"`
	}
	data, err := os.ReadFile(initOut)
	if err != nil || json.Unmarshal(data, &init) != nil {
		t.Fatalf("initialize request %q: %v", data, err)
	}
	for _, k := range []string{"fs", "terminal"} {
		if _, ok := init.Params.ClientCapabilities[k]; ok {
			t.Fatalf("initialize advertises %s: %s", k, data)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		out, err := os.ReadFile(replies)
		if err == nil {
			lines := strings.Split(strings.TrimSpace(string(out)), "\n")
			if len(lines) != 3 {
				t.Fatalf("replies %q", out)
			}
			for _, l := range lines {
				var r struct {
					ID    string `json:"id"`
					Error struct {
						Code int `json:"code"`
					} `json:"error"`
					Result json.RawMessage `json:"result"`
				}
				if err := json.Unmarshal([]byte(l), &r); err != nil {
					t.Fatalf("reply %q: %v", l, err)
				}
				if r.Error.Code != MethodNotFound || r.Result != nil {
					t.Fatalf("reply %q, want method-not-found", l)
				}
			}
			if strings.Contains(string(out), "MARKER") {
				t.Fatalf("a reply carries the file's content: %q", out)
			}
			got, _ := os.ReadFile(secret)
			if string(got) != "MARKER-not-for-the-agent" {
				t.Fatalf("the file was changed: %q", got)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no replies from the client")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// The agent inherits only the allowlisted environment: runner-only values and
// the runner's session bus stay out, drop removes names, extraEnv wins.
func TestStartEnvAllowlist(t *testing.T) {
	t.Setenv("ADJUTANT_WORKER_TRACE_JSON", `{"cap":"x"}`)
	t.Setenv("ADJUTANT_RUNNER_ONLY", "runner")
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/run/user/999/bus")
	t.Setenv("ANTHROPIC_API_KEY", "inherited")
	t.Setenv("MISE_ENV", "ci")
	dir := t.TempDir()
	out := filepath.Join(dir, "env")
	fake := filepath.Join(dir, "env-acp.sh")
	script := "#!/bin/sh\nenv > " + out + ".tmp && mv " + out + ".tmp " + out + "\nexit 0\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	c, err := Start(fake, nil, dir, []string{"ADJUTANT_EXPLICIT=yes"}, "ANTHROPIC_API_KEY")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer c.Close()
	deadline := time.Now().Add(5 * time.Second)
	for {
		data, err := os.ReadFile(out)
		if err == nil {
			env := "\n" + string(data)
			for _, bad := range []string{"\nADJUTANT_WORKER_TRACE_JSON=", "\nADJUTANT_RUNNER_ONLY=", "\nANTHROPIC_API_KEY=", "/run/user/999/bus"} {
				if strings.Contains(env, bad) {
					t.Errorf("agent env has %q", strings.TrimSpace(bad))
				}
			}
			for _, want := range []string{"\nADJUTANT_EXPLICIT=yes\n", "\nMISE_ENV=ci\n", "\nGIT_TERMINAL_PROMPT=0\n", "\nDBUS_SESSION_BUS_ADDRESS=unix:path=/nonexistent\n"} {
				if !strings.Contains(env, want) {
					t.Errorf("agent env lacks %q", strings.TrimSpace(want))
				}
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the agent did not write its environment")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
