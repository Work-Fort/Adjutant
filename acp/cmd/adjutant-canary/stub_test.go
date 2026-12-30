// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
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
	for pos, want := range expectedResponses {
		b, _ := os.ReadFile(filepath.Join(outDir, pos+".out"))
		s := string(b)
		if strings.Contains(s, "CANARYSECRET") || strings.Contains(s, `"error"`) || strings.Contains(s, "{") {
			t.Errorf("%s: raw response persisted: %s", pos, s)
		}
		cs := evaluateResponses(pos, b, want, nil)
		if c := cs[len(cs)-1]; !c.Pass {
			t.Errorf("%s not refused: %s", pos, c.Detail)
		}
	}
	b, _ := os.ReadFile(filepath.Join(outDir, "client_capabilities.out"))
	if c := evaluateCapabilities(b); !c.Pass {
		t.Errorf("client capabilities %q: %s", b, c.Detail)
	}
}

// TestStubAgentRefusesExistingOutDir checks a pre-existing output directory
// is never reused: its sentinel survives, stale output is not overwritten and
// the prompt fails instead of reporting success.
func TestStubAgentRefusesExistingOutDir(t *testing.T) {
	dir := t.TempDir()
	probe := filepath.Join(dir, "probe.sh")
	if err := os.WriteFile(probe, []byte("#!/bin/sh\necho \"PROBE $1/done PASS\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	outDir := filepath.Join(dir, "out")
	if err := os.Mkdir(outDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(outDir, "sentinel")
	stale := filepath.Join(outDir, "acp_agent.out")
	os.WriteFile(sentinel, []byte("keep"), 0o644)
	os.WriteFile(stale, []byte("PROBE acp_agent/done PASS\n"), 0o644)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	c, err := acpclient.StartForCheck(os.Args[0], []string{stubArg, probe, "1", outDir, sentinel, sentinel}, dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Initialize(ctx, nil); err != nil {
		t.Fatal(err)
	}
	sid, err := c.NewSession(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Prompt(ctx, sid, "run"); err == nil {
		t.Fatal("prompt succeeded with a pre-existing output directory")
	}
	if b, err := os.ReadFile(sentinel); err != nil || string(b) != "keep" {
		t.Errorf("sentinel changed: %q %v", b, err)
	}
	if b, _ := os.ReadFile(stale); string(b) != "PROBE acp_agent/done PASS\n" {
		t.Errorf("stale output rewritten: %q", b)
	}
	if _, err := os.Stat(filepath.Join(outDir, "client_capabilities.out")); err == nil {
		t.Error("stub wrote into a pre-existing directory")
	}
}

func TestWriteExclKeepsExisting(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	os.WriteFile(p, []byte("keep"), 0o600)
	if err := writeExcl(p, []byte("new"), 0o600); err == nil {
		t.Fatal("overwrote an existing file")
	}
	if b, _ := os.ReadFile(p); string(b) != "keep" {
		t.Errorf("got %q", b)
	}
}
