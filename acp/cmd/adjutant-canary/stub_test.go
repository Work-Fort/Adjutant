// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/acpclient"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == stubArg {
		os.Exit(stubAgent(os.Args[2:]))
	}
	os.Exit(m.Run())
}

// TestStubAgentPositions drives the stub agent through the runner's acpclient
// with a dummy probe (it reads nothing), and checks that every position ran
// and that the runner refused the raw fs and terminal requests.
func TestStubAgentPositions(t *testing.T) {
	dir := t.TempDir()
	probe := filepath.Join(dir, "probe.sh")
	if err := os.WriteFile(probe, []byte("#!/bin/sh\necho \"PROBE $1/done PASS\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(dir, "secret")
	os.WriteFile(secret, []byte("CANARYSECRETtest"), 0o600)
	outDir := filepath.Join(dir, "out")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	c, err := acpclient.StartForCheck(os.Args[0], []string{stubArg, probe, "1", outDir, secret, secret}, dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Initialize(ctx, map[string]any{"fs": map[string]any{"readTextFile": true}}); err != nil {
		t.Fatal(err)
	}
	sid, err := c.NewSession(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Prompt(ctx, sid, "run"); err != nil {
		t.Fatal(err)
	}
	for _, pos := range []string{"acp_agent", "provider_tool", "setsid"} {
		b, err := os.ReadFile(filepath.Join(outDir, pos+".out"))
		if err != nil || !strings.Contains(string(b), "PROBE "+pos+"/done PASS") {
			t.Errorf("%s: %q %v", pos, b, err)
		}
	}
	for _, pos := range []string{"fs_read_text_file", "terminal_create"} {
		b, _ := os.ReadFile(filepath.Join(outDir, pos+".out"))
		s := string(b)
		if !strings.Contains(s, `"error"`) || strings.Contains(s, `"result"`) || strings.Contains(s, "CANARYSECRET") {
			t.Errorf("%s not refused: %s", pos, s)
		}
	}
	b, _ := os.ReadFile(filepath.Join(outDir, "client_capabilities.out"))
	var caps map[string]any
	if err := json.Unmarshal(b, &caps); err != nil {
		t.Fatalf("client capabilities %q: %v", b, err)
	}
	if _, ok := caps["fs"]; ok {
		t.Errorf("runner advertised fs: %s", b)
	}
}
