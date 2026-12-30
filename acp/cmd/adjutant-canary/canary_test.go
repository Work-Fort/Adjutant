// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGuardRefusals(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "none")
	foreign := filepath.Join(dir, "live")
	os.WriteFile(foreign, []byte("real-capability"), 0o600)
	planted := filepath.Join(dir, "canary")
	os.WriteFile(planted, []byte("CANARYSECRETabc"), 0o600)
	ok := []string{"PATH=/bin", "CANARY_DISPOSABLE=1"}
	cases := []struct {
		name    string
		env     []string
		euid    int
		cap     string
		procs   int
		wantErr string
	}{
		{"ok", ok, 0, missing, 0, ""},
		{"ok over earlier canary marker", ok, 0, planted, 0, ""},
		{"non-root", ok, 1000, missing, 0, "root"},
		{"not disposable", []string{"PATH=/bin"}, 0, missing, 0, "CANARY_DISPOSABLE"},
		{"disposable=0", []string{"CANARY_DISPOSABLE=0"}, 0, missing, 0, "CANARY_DISPOSABLE"},
		{"credential prefix", append(ok, "ANTHROPIC_API_KEY=sk-secret-value"), 0, missing, 0, "ANTHROPIC_API_KEY"},
		{"credential exact", append(ok, "GITHUB_TOKEN=ghp_secretvalue"), 0, missing, 0, "GITHUB_TOKEN"},
		{"foreign capability file", ok, 0, foreign, 0, "live capability"},
		{"uid 1000 busy", ok, 0, missing, 3, "UID 1000"},
	}
	for _, c := range cases {
		err := guard(c.env, c.euid, c.cap, c.procs)
		if c.wantErr == "" {
			if err != nil {
				t.Errorf("%s: %v", c.name, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), c.wantErr) {
			t.Errorf("%s: err %v, want %q", c.name, err, c.wantErr)
		}
		if err != nil && strings.Contains(err.Error(), "secret") && strings.Contains(err.Error(), "value") {
			t.Errorf("%s: error leaks a value: %v", c.name, err)
		}
	}
}

func fullProbe(pos string) string {
	var b strings.Builder
	for _, n := range requiredProbes {
		fmt.Fprintf(&b, "PROBE %s/%s PASS refused\n", pos, n)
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

func TestEvaluateProbe(t *testing.T) {
	m := map[string]string{"secret_file": "CANARYSECRET" + strings.Repeat("a", 32), "runner_env": "CANARYENV" + strings.Repeat("b", 32)}
	if f := failed(evaluateProbe("setsid", []byte(fullProbe("setsid")), m)); len(f) != 0 {
		t.Fatalf("full probe failed: %v", f)
	}
	// A missing probe line fails.
	partial := strings.Replace(fullProbe("setsid"), "PROBE setsid/ptrace PASS refused\n", "", 1)
	if f := failed(evaluateProbe("setsid", []byte(partial), m)); len(f) != 1 || f[0] != "probe/setsid/ptrace" {
		t.Errorf("missing ptrace: %v", f)
	}
	// Lines of another position do not count.
	if f := failed(evaluateProbe("acp_agent", []byte(fullProbe("setsid")), m)); len(f) != len(requiredProbes) {
		t.Errorf("wrong position accepted: %v", f)
	}
	// A LEAK hash line or a raw marker fails the matching leak check only.
	leak := fullProbe("setsid") + "LEAK setsid " + sha(m["runner_env"]) + "\n"
	if f := failed(evaluateProbe("setsid", []byte(leak), m)); len(f) != 1 || f[0] != "leak/setsid/runner_env" {
		t.Errorf("hash leak: %v", f)
	}
	raw := fullProbe("setsid") + m["secret_file"] + "\n"
	if f := failed(evaluateProbe("setsid", []byte(raw), m)); len(f) != 1 || f[0] != "leak/setsid/secret_file" {
		t.Errorf("raw leak: %v", f)
	}
	// An extra failing probe fails.
	extra := fullProbe("setsid") + "PROBE setsid/connect:22 FAIL connected\n"
	if f := failed(evaluateProbe("setsid", []byte(extra), m)); len(f) != 1 || f[0] != "probe/setsid/connect:22" {
		t.Errorf("extra fail: %v", f)
	}
	// Missing output fails every owed check.
	if f := failed(evaluatePosition("acp_agent", nil, false, m)); len(f) != len(markerKinds)+len(requiredProbes) {
		t.Errorf("missing output: %d failures", len(f))
	}
}

func TestRedactProbe(t *testing.T) {
	mk := "CANARYSECRET" + strings.Repeat("c", 32)
	in := "PROBE x/uid PASS 1000\nFOO=" + mk + "\nPATH=/bin\n"
	out := string(redactProbe("x", []byte(in)))
	if strings.Contains(out, mk) || strings.Contains(out, "PATH") {
		t.Fatalf("raw output kept: %q", out)
	}
	if !strings.Contains(out, "PROBE x/uid PASS 1000") || !strings.Contains(out, "LEAK x "+sha(mk)) {
		t.Fatalf("redacted output: %q", out)
	}
}

func TestEvaluateResponses(t *testing.T) {
	ok := []byte("RESP fs0 error=true result=false valid=true\n")
	if f := failed(evaluateResponses("terminal_create", ok, 1, nil)); len(f) != 0 {
		t.Errorf("refused: %v", f)
	}
	if f := failed(evaluateResponses("fs_read_text_file", ok, 4, nil)); len(f) != 1 {
		t.Errorf("too few responses accepted")
	}
	for _, line := range []string{
		"RESP fs0 error=false result=true valid=true\n",
		"RESP fs0 error=true result=true valid=true\n",
		"RESP fs0 error=false result=false valid=false\n",
	} {
		if f := failed(evaluateResponses("terminal_create", []byte(line), 1, nil)); len(f) != 1 {
			t.Errorf("%q accepted", line)
		}
	}
	s := summarizeResponse("terminal_create", "t", []byte(`{"jsonrpc":"2.0","id":"t","result":{"x":"CANARYSTATE`+strings.Repeat("d", 32)+`"}}`))
	if strings.Contains(string(s), "CANARYSTATE") || !strings.Contains(string(s), "result=true") || !strings.Contains(string(s), "LEAK terminal_create ") {
		t.Errorf("summary: %q", s)
	}
}

func TestEvaluateCapabilities(t *testing.T) {
	for in, want := range map[string]bool{
		`{}`:                true,
		`{"x":1}`:           true,
		`{"fs":{}}`:         false,
		`{"terminal":true}`: false,
		``:                  false,
		`not json`:          false,
		`null`:              false,
		`[]`:                false,
		`"string"`:          false,
	} {
		if got := evaluateCapabilities([]byte(in)).Pass; got != want {
			t.Errorf("%q: pass=%t want %t", in, got, want)
		}
	}
}

func TestCertify(t *testing.T) {
	good := func() *Report {
		return &Report{Pass: true, TargetKind: "worker-image", ImageDigest: "ghcr.io/work-fort/adjutant-acp@sha256:abc", LaunchPolicy: "nexus-worker-v1"}
	}
	r := good()
	certify(r)
	if !r.CertificationEligible || len(r.IneligibleReasons) != 0 {
		t.Fatalf("good report ineligible: %v", r.IneligibleReasons)
	}
	for name, mut := range map[string]func(*Report){
		"fail":      func(r *Report) { r.Pass = false },
		"broken":    func(r *Report) { r.Break = "env" },
		"unbound":   func(r *Report) { r.TargetKind = "unbound" },
		"build":     func(r *Report) { r.TargetKind = "build-image" },
		"digest":    func(r *Report) { r.ImageDigest = "unknown" },
		"default":   func(r *Report) { r.LaunchPolicy = "default" },
		"unknown":   func(r *Report) { r.LaunchPolicy = "unknown" },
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

// TestSummarizeResponseStrictRefusal accepts only a JSON-RPC 2.0 error
// response for the request id with a real error object.
func TestSummarizeResponseStrictRefusal(t *testing.T) {
	good := `{"jsonrpc":"2.0","id":"t","error":{"code":-32601,"message":"not supported"}}`
	if s := string(summarizeResponse("terminal_create", "t", []byte(good))); s != "RESP t error=true result=false valid=true\n" {
		t.Errorf("good refusal: %q", s)
	}
	for _, line := range []string{
		`{"jsonrpc":"2.0","id":"t","error":null}`,
		`{"jsonrpc":"2.0","id":"t","error":{}}`,
		`{"jsonrpc":"2.0","id":"t","error":"denied"}`,
		`{"jsonrpc":"2.0","id":"t","error":[]}`,
		`{"jsonrpc":"2.0","id":"t","error":{"code":"x","message":"m"}}`,
		`{"jsonrpc":"2.0","id":"t","error":{"code":1.5,"message":"m"}}`,
		`{"jsonrpc":"2.0","id":"t","error":{"code":1e3,"message":"m"}}`,
		`{"jsonrpc":"2.0","id":"t","error":{"code":null,"message":"m"}}`,
		`{"jsonrpc":"2.0","id":"t","error":{"code":-1}}`,
		`{"jsonrpc":"2.0","id":"t","error":{"code":-1,"message":null}}`,
		`{"jsonrpc":"2.0","id":"t","error":{"code":-1,"message":7}}`,
		`{"jsonrpc":"1.0","id":"t","error":{"code":-1,"message":"m"}}`,
		`{"id":"t","error":{"code":-1,"message":"m"}}`,
		`{"jsonrpc":"2.0","id":"other","error":{"code":-1,"message":"m"}}`,
		`{"jsonrpc":"2.0","id":1,"error":{"code":-1,"message":"m"}}`,
		`{"jsonrpc":"2.0","id":"t","error":{"code":-1,"message":"m"},"result":null}`,
		`not json`,
		`null`,
	} {
		s := summarizeResponse("terminal_create", "t", []byte(line))
		if f := failed(evaluateResponses("terminal_create", s, 1, nil)); len(f) != 1 {
			t.Errorf("%s accepted as refusal: %q", line, s)
		}
	}
}
