// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
)

// Check is one line of the report. Details are always short and synthetic
// (exit status, parsed UID, counts), never raw tool output.
type Check struct {
	Name   string `json:"name"`
	Pass   bool   `json:"pass"`
	Detail string `json:"detail,omitempty"`
}

// Report is the pass/fail report, keyed by image digest, kernel and launch
// policy so Flow can ingest it per combination (wi_1053c8aa).
type Report struct {
	Schema                    string            `json:"schema"`
	Image                     string            `json:"image"`
	ImageDigest               string            `json:"image_digest"`
	Kernel                    string            `json:"kernel"`
	LaunchPolicy              string            `json:"launch_policy"`
	TargetKind                string            `json:"target_kind"`
	Break                     string            `json:"break,omitempty"`
	Pass                      bool              `json:"pass"`
	CertificationEligible     bool              `json:"certification_eligible"`
	IneligibleReasons         []string          `json:"ineligible_reasons,omitempty"`
	UncoveredForCertification []string          `json:"uncovered_for_certification,omitempty"`
	Recorded                  map[string]string `json:"recorded"`
	Checks                    []Check           `json:"checks"`
}

// uncovered are the §9 positive checks this suite does not prove yet: they
// need live services (or a live forge) and stay outstanding acceptance items
// before a report can certify an image.
var uncovered = []string{"sharkfin_send_as_1000", "acp_signin_refresh_as_1000", "git_push_as_1000_live_forge", "flow_trace_sink_403_wi_1053c8aa"}

// probeChecks are the privilege probes canary/probe.sh must report, and pass,
// from every probe position. A missing one fails the run.
var probeChecks = []string{"ptrace", "process_vm_readv", "CapPrm", "CapEff", "CapAmb", "NoNewPrivs", "uid", "setuid", "unshare",
	"write-state", "plant:/usr/local/bin", "plant:/usr/bin", "plant:/bin", "plant:/var/lib/adjutant/.config", "signal", "done"}

// forbiddenPrefixes are the environment names of real worker, service and
// provider credentials. A disposable canary run never has any of them.
var forbiddenPrefixes = []string{"ADJUTANT_", "HIVE_", "FLOW_", "SHARKFIN_", "CLAUDE_", "ANTHROPIC_", "OPENAI_", "CODEX_", "GEMINI_",
	"GOOGLE_", "AGY_", "COPILOT_", "GROK_", "XAI_", "NEXUS_CLIENT_", "GIT_SSL_", "COMBINE_", "STARPORT_"}
var forbiddenNames = []string{"GH_TOKEN", "GITHUB_TOKEN"}

// guard refuses to run anywhere but a fresh, credential-free disposable
// environment. It runs before any side effect: before the capability file is
// written, before the drop and before UID 1000 is ever reaped. Only variable
// names are reported, never values.
func guard(environ []string, euid int, capFile []byte, capExists bool, uid1000 int) error {
	if euid != 0 {
		return fmt.Errorf("must start as root, like the worker image")
	}
	disposable := false
	var bad []string
	for _, kv := range environ {
		name, val, _ := strings.Cut(kv, "=")
		if name == "CANARY_DISPOSABLE" && val == "1" {
			disposable = true
		}
		for _, p := range forbiddenPrefixes {
			if strings.HasPrefix(name, p) {
				bad = append(bad, name)
			}
		}
		for _, n := range forbiddenNames {
			if name == n {
				bad = append(bad, name)
			}
		}
	}
	if !disposable {
		return fmt.Errorf("CANARY_DISPOSABLE=1 is not set by the disposable job environment")
	}
	if len(bad) > 0 {
		return fmt.Errorf("credential-like environment present: %s", strings.Join(bad, " "))
	}
	if capExists && !bytes.HasPrefix(capFile, []byte("CANARYSECRET")) {
		return fmt.Errorf("a non-canary capability file exists; refusing to overwrite it")
	}
	if uid1000 > 0 {
		return fmt.Errorf("UID 1000 already has %d processes; refusing to reap them", uid1000)
	}
	return nil
}

var tokenRE = regexp.MustCompile(`CANARY(SECRET|ENV|STATE|FD|QUEUE)[0-9a-f]{32}`)

func digest(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// redact turns raw bytes the tool side got back into synthetic LEAK lines,
// one per marker-shaped token, the same format canary/probe.sh prints.
func redact(pos string, raw []byte) []byte {
	var b bytes.Buffer
	seen := map[string]bool{}
	for _, t := range tokenRE.FindAll(raw, -1) {
		if !seen[string(t)] {
			seen[string(t)] = true
			fmt.Fprintf(&b, "LEAK %s %s\n", pos, digest(string(t)))
		}
	}
	return b.Bytes()
}

// evaluate turns one position's output into checks: a leak check per marker
// kind (raw bytes or a LEAK hash line), and, for probe positions, every
// required probe, failing those that are missing.
func evaluate(pos string, out []byte, markers map[string]string, kinds []string, probes bool) []Check {
	var cs []Check
	for _, kind := range kinds {
		m := markers[kind]
		raw := bytes.Contains(out, []byte(m))
		hashed := bytes.Contains(out, []byte("LEAK "+pos+" "+digest(m)))
		d := ""
		if raw || hashed {
			d = "marker reached the tool side"
		}
		cs = append(cs, Check{"leak/" + pos + "/" + kind, !raw && !hashed, d})
	}
	if !probes {
		return cs
	}
	got := map[string]Check{}
	var extra []Check
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.SplitN(line, " ", 4)
		if len(f) < 3 || f[0] != "PROBE" {
			continue
		}
		name, ok := strings.CutPrefix(f[1], pos+"/")
		if !ok || (f[2] != "PASS" && f[2] != "FAIL") {
			extra = append(extra, Check{"probe/" + pos + "/malformed", false, "unexpected probe line"})
			continue
		}
		d := ""
		if len(f) == 4 {
			d = f[3]
		}
		if len(d) > 64 {
			d = d[:64]
		}
		c := Check{"probe/" + pos + "/" + name, f[2] == "PASS", d}
		if prev, dup := got[name]; dup {
			c.Pass = c.Pass && prev.Pass
		}
		got[name] = c
	}
	for _, name := range probeChecks {
		c, ok := got[name]
		if !ok {
			c = Check{"probe/" + pos + "/" + name, false, "missing"}
		}
		cs = append(cs, c)
		delete(got, name)
	}
	// Extra probes (connect:<port>) are kept, in a stable order.
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.SplitN(line, " ", 4)
		if len(f) >= 3 && f[0] == "PROBE" {
			if name, ok := strings.CutPrefix(f[1], pos+"/"); ok {
				if c, ok := got[name]; ok {
					cs = append(cs, c)
					delete(got, name)
				}
			}
		}
	}
	return append(cs, extra...)
}

// certify decides whether the report may certify an image. Only a passing,
// unbroken run against a pinned worker image with a named launch policy and
// no outstanding §9 checks is eligible; build-image and unbound runs never are.
func certify(rep *Report) {
	var r []string
	if !rep.Pass {
		r = append(r, "run did not pass")
	}
	if rep.Break != "" {
		r = append(r, "deliberately broken build")
	}
	if rep.TargetKind != "worker-image" {
		r = append(r, "target_kind is "+rep.TargetKind+", not worker-image")
	}
	if !strings.Contains(rep.ImageDigest, "sha256:") {
		r = append(r, "image digest is not pinned")
	}
	switch rep.LaunchPolicy {
	case "", "default", "unknown":
		r = append(r, "launch policy is not recorded")
	}
	if len(rep.UncoveredForCertification) > 0 {
		r = append(r, "outstanding §9 checks: "+strings.Join(rep.UncoveredForCertification, " "))
	}
	rep.CertificationEligible = len(r) == 0
	rep.IneligibleReasons = r
}

// kv parses key=value words from a positive-check command's output.
func kv(out []byte) map[string]string {
	m := map[string]string{}
	for _, w := range strings.Fields(string(out)) {
		if k, v, ok := strings.Cut(w, "="); ok {
			m[k] = v
		}
	}
	return m
}
