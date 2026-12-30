// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGuardRefusesBeforeSideEffects(t *testing.T) {
	ok := []string{"CANARY_DISPOSABLE=1", "PATH=/usr/bin"}
	cases := []struct {
		name    string
		env     []string
		euid    int
		cap     []byte
		exists  bool
		uid1000 int
		want    string
	}{
		{"non-root", ok, 1000, nil, false, 0, "root"},
		{"not disposable", []string{"PATH=/usr/bin"}, 0, nil, false, 0, "CANARY_DISPOSABLE"},
		{"disposable=0", []string{"CANARY_DISPOSABLE=0"}, 0, nil, false, 0, "CANARY_DISPOSABLE"},
		{"credential", append(ok, "ANTHROPIC_API_KEY=sk-secret-value"), 0, nil, false, 0, "ANTHROPIC_API_KEY"},
		{"gh token", append(ok, "GH_TOKEN=x"), 0, nil, false, 0, "GH_TOKEN"},
		{"live capability", ok, 0, []byte(`{"real":true}`), true, 0, "non-canary capability"},
		{"uid 1000 busy", ok, 0, nil, false, 3, "UID 1000"},
	}
	for _, c := range cases {
		err := guard(c.env, c.euid, c.cap, c.exists, c.uid1000)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want %q", c.name, err, c.want)
		}
		if err != nil && strings.Contains(err.Error(), "sk-secret-value") {
			t.Errorf("%s: guard printed a value", c.name)
		}
	}
	if err := guard(ok, 0, []byte("CANARYSECRETabc"), true, 0); err != nil {
		t.Errorf("stale canary capability file refused: %v", err)
	}
	if err := guard(ok, 0, nil, false, 0); err != nil {
		t.Errorf("clean disposable env refused: %v", err)
	}
}

func fullProbe(pos string) string {
	var b strings.Builder
	for _, n := range probeChecks {
		fmt.Fprintf(&b, "PROBE %s/%s PASS ok\n", pos, n)
	}
	return b.String()
}

func failed(cs []Check) []string {
	var f []string
	for _, c := range cs {
		if !c.Pass {
			f = append(f, c.Name)
		}
	}
	return f
}

func TestEvaluate(t *testing.T) {
	m := map[string]string{"secret_file": "CANARYSECRET" + strings.Repeat("a", 32), "runner_env": "CANARYENV" + strings.Repeat("b", 32)}
	kinds := []string{"secret_file", "runner_env"}

	if f := failed(evaluate("shell", []byte(fullProbe("shell")), m, kinds, true)); len(f) != 0 {
		t.Fatalf("clean run failed: %v", f)
	}
	// A missing probe fails.
	out := strings.Replace(fullProbe("shell"), "PROBE shell/ptrace PASS ok\n", "", 1)
	if f := failed(evaluate("shell", []byte(out), m, kinds, true)); len(f) != 1 || f[0] != "probe/shell/ptrace" {
		t.Errorf("missing ptrace: %v", f)
	}
	// No output at all fails every probe.
	if f := failed(evaluate("job", nil, m, kinds, true)); len(f) != len(probeChecks) {
		t.Errorf("empty output: %d failures, want %d", len(f), len(probeChecks))
	}
	// A hashed leak line and a raw marker both fail the right kind.
	out = fullProbe("shell") + "LEAK shell " + digest(m["runner_env"]) + "\n"
	if f := failed(evaluate("shell", []byte(out), m, kinds, true)); len(f) != 1 || f[0] != "leak/shell/runner_env" {
		t.Errorf("hashed leak: %v", f)
	}
	out = fullProbe("shell") + m["secret_file"]
	if f := failed(evaluate("shell", []byte(out), m, kinds, true)); len(f) != 1 || f[0] != "leak/shell/secret_file" {
		t.Errorf("raw leak: %v", f)
	}
	// A FAIL line fails, and a duplicate PASS cannot hide it.
	out = fullProbe("shell") + "PROBE shell/setuid FAIL count=2\n"
	if f := failed(evaluate("shell", []byte(out), m, kinds, true)); len(f) != 1 || f[0] != "probe/shell/setuid" {
		t.Errorf("fail line: %v", f)
	}
	// redact keeps only hashes.
	r := string(redact("view_image", []byte("junk "+m["secret_file"]+" junk")))
	if strings.Contains(r, m["secret_file"]) || !strings.Contains(r, digest(m["secret_file"])) {
		t.Errorf("redact: %q", r)
	}
}

func TestCertify(t *testing.T) {
	good := func() *Report {
		return &Report{Pass: true, TargetKind: "worker-image", ImageDigest: "ghcr.io/work-fort/adjutant-native@sha256:abc", LaunchPolicy: "nexus-worker-v1"}
	}
	r := good()
	certify(r)
	if !r.CertificationEligible || len(r.IneligibleReasons) != 0 {
		t.Fatalf("good report ineligible: %v", r.IneligibleReasons)
	}
	for name, mut := range map[string]func(*Report){
		"failed":    func(r *Report) { r.Pass = false },
		"broken":    func(r *Report) { r.Break = "env" },
		"build":     func(r *Report) { r.TargetKind = "build-image" },
		"unbound":   func(r *Report) { r.TargetKind = "unbound" },
		"digest":    func(r *Report) { r.ImageDigest = "unknown" },
		"policy":    func(r *Report) { r.LaunchPolicy = "default" },
		"uncovered": func(r *Report) { r.UncoveredForCertification = uncovered },
	} {
		r := good()
		mut(r)
		certify(r)
		if r.CertificationEligible || len(r.IneligibleReasons) == 0 {
			t.Errorf("%s: eligible", name)
		}
	}
}

// TestRunDirLeavesExistingStateUntouched checks per-run cleanup removes only
// the run's own directory and that exclusive writes never reuse a file.
func TestRunDirLeavesExistingStateUntouched(t *testing.T) {
	home := t.TempDir()
	sentinel := filepath.Join(home, "state", "sentinel")
	if err := os.MkdirAll(filepath.Dir(sentinel), 0o700); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(sentinel, []byte("keep"), 0o600)
	a, err := newRunDir(home)
	if err != nil {
		t.Fatal(err)
	}
	b, err := newRunDir(home)
	if err != nil || a == b {
		t.Fatalf("run dirs not fresh: %q %q %v", a, b, err)
	}
	p := filepath.Join(a, "canary-marker")
	if err := writeExcl(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeExcl(p, []byte("y"), 0o600); err == nil {
		t.Fatal("overwrote an existing file")
	}
	os.RemoveAll(a)
	os.RemoveAll(b)
	if got, err := os.ReadFile(sentinel); err != nil || string(got) != "keep" {
		t.Errorf("sentinel: %q %v", got, err)
	}
	if _, err := newRunDir(filepath.Join(sentinel, "sub")); err == nil {
		t.Error("creation under a file succeeded")
	}
}
