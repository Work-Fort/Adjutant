// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"crypto/tls"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/acp/internal/network"
	"github.com/Work-Fort/Adjutant/acp/internal/network/networktest"
)

// The agent reaches its vendor through a proxy that needs a password and
// inspects traffic, and its output does not bring the password into the log.
func TestAgentUsesTheCompanyProxy(t *testing.T) {
	out := networktest.InChild(t, func() {
		for _, version := range []uint16{tls.VersionTLS12, tls.VersionTLS13} {
			company := networktest.NewCA(t, "company")
			proxy := networktest.NewProxy(t, company, version, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, "{}")
			})
			h := newWorkerHarness(t, "ok", map[string]string{
				network.ProxyFileEnv:   networktest.WriteFile(t, "HTTPS_PROXY="+proxy.URL+"\n"),
				network.ExtraCAFileEnv: company.File,
			})
			agent := filepath.Join(h.root, "agent")
			script := "#!/usr/bin/env bash\ncurl -fsS https://vendor.example/x >&2\necho \" agent uses $HTTPS_PROXY\" >&2\n" +
				"printf 'unfinished %s' \"$https_proxy\" >&2\nexec " + shellQuote(os.Getenv("ADJUTANT_ACP_BIN")) + "\n"
			if err := os.WriteFile(agent, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("ADJUTANT_ACP_BIN", agent)
			if code := runWithArgs(t, "--work-item", "wi_e2e"); code != 0 {
				t.Fatalf("exit code %d", code)
			}
			if got := proxy.Requests(); !slices.Equal(got, []string{tls.VersionName(version) + " https://vendor.example/x"}) {
				t.Errorf("requests %q", got)
			}
		}
	})
	if strings.Count(out, "agent uses [proxy]\n") != 2 || strings.Count(out, "unfinished [proxy]") != 2 {
		t.Errorf("the output of the agent is not in the log:\n%s", out)
	}
	if strings.Contains(out, "127.0.0.1") || strings.Contains(out, "s3cret") {
		t.Errorf("the log names the proxy:\n%s", out)
	}
}

func TestBadNetworkFilesStopTheRunner(t *testing.T) {
	for _, variable := range []string{network.ProxyFileEnv, network.ExtraCAFileEnv} {
		for _, args := range [][]string{nil, {"--auth-keeper"}, {"--check"}, {"--work-item", "wi_e2e"}} {
			h := newWorkerHarness(t, "ok", map[string]string{network.ProxyFileEnv: "", network.ExtraCAFileEnv: ""})
			t.Setenv(variable, filepath.Join(t.TempDir(), "missing"))
			var logs bytes.Buffer
			log.SetOutput(&logs)
			code := runWithArgs(t, args...)
			log.SetOutput(os.Stderr)
			if code != 2 || !strings.Contains(logs.String(), "network settings: "+variable+": ") || readLog(t, h.flowLog) != "" {
				t.Errorf("%s %v: code %d, log %s", variable, args, code, logs.String())
			}
		}
	}
}
