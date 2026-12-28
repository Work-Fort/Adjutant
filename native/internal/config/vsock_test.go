// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/network"
)

func envLookup(env map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	}
}

func vsockEnv(extra ...string) map[string]string {
	env := map[string]string{
		"ADJUTANT_OPENAI_BASE_URL": "vsock://2:1025",
		"ADJUTANT_OPENAI_MODEL":    "m",
	}
	for i := 0; i+1 < len(extra); i += 2 {
		env[extra[i]] = extra[i+1]
	}
	return env
}

func TestLoadVsockBaseURL(t *testing.T) {
	for raw, harness := range map[string]string{"vsock://2:1025": "", "vsock://2:1025/": "", "vsock://2:1025/v1": "responses-loop", "vsock://2:1025/v1/": "openai-loop"} {
		env := vsockEnv("ADJUTANT_OPENAI_BASE_URL", raw, "ADJUTANT_HARNESS", harness)
		cfg, err := LoadFromLookup(envLookup(env))
		if err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		if cfg.OpenAIBaseURL != "vsock://2:1025/v1" {
			t.Errorf("%s: base URL %q", raw, cfg.OpenAIBaseURL)
		}
		want := harness
		if want == "" {
			want = HarnessOpenAILoop
		}
		if cfg.Harness != want {
			t.Errorf("%s: harness %q, want %q", raw, cfg.Harness, want)
		}
	}
}

func TestLoadVsockRefused(t *testing.T) {
	cases := map[string][]string{
		"cid":        {"ADJUTANT_OPENAI_BASE_URL", "vsock://3:1025/v1"},
		"kata port":  {"ADJUTANT_OPENAI_BASE_URL", "vsock://2:1024/v1"},
		"path":       {"ADJUTANT_OPENAI_BASE_URL", "vsock://2:1025/v1/models"},
		"query":      {"ADJUTANT_OPENAI_BASE_URL", "vsock://2:1025/v1?a=b"},
		"userinfo":   {"ADJUTANT_OPENAI_BASE_URL", "vsock://u:p@2:1025/v1"},
		"key":        {"ADJUTANT_OPENAI_API_KEY", "sk-test"},
		"provider":   {"ADJUTANT_PROVIDER", "anthropic", "ADJUTANT_ANTHROPIC_BASE_URL", "vsock://2:1025"},
		"harness":    {"ADJUTANT_HARNESS", "anthropic-loop"},
		"hive":       {"HIVE_URL", "https://hive.invalid"},
		"webhook":    {"ADJUTANT_WEBHOOK_URLS", "https://hook.invalid/x"},
		"local mode": {"ADJUTANT_LOCAL_MODE", "docker"},
	}
	for name, extra := range cases {
		if _, err := LoadFromLookup(envLookup(vsockEnv(extra...))); err == nil {
			t.Errorf("%s: accepted", name)
		} else if strings.Contains(err.Error(), "sk-test") || strings.Contains(err.Error(), "u:p") {
			t.Errorf("%s: error leaks a secret: %v", name, err)
		}
	}
}

func TestCheckVsockRun(t *testing.T) {
	if err := CheckVsockRun(envLookup(map[string]string{"ADJUTANT_OPENAI_BASE_URL": "https://api.invalid/v1", "HIVE_URL": "x"}), false); err != nil {
		t.Fatalf("non-vsock: %v", err)
	}
	if err := CheckVsockRun(envLookup(vsockEnv()), true); err != nil {
		t.Fatalf("standalone prompt run: %v", err)
	}
	if err := CheckVsockRun(envLookup(vsockEnv()), false); !errors.Is(err, ErrVsockRun) {
		t.Fatalf("non-prompt mode: %v", err)
	}
	if err := CheckVsockRun(envLookup(vsockEnv("ADJUTANT_OPENAI_BASE_URL", "", "ADJUTANT_NATIVE_BASE_URL", "VSOCK://2:1025")), false); !errors.Is(err, ErrVsockRun) {
		t.Fatalf("native variable, upper case: %v", err)
	}
	for _, name := range vsockForbiddenEnv {
		for _, n := range []string{name, strings.ToLower(name)} {
			err := CheckVsockRun(envLookup(vsockEnv(n, "secret-value")), true)
			if !errors.Is(err, ErrVsockRun) || !strings.Contains(err.Error(), n) {
				t.Errorf("%s: %v", n, err)
			} else if strings.Contains(err.Error(), "secret-value") {
				t.Errorf("%s: error holds the value", n)
			}
		}
	}
	// Blank values do not count.
	if err := CheckVsockRun(envLookup(vsockEnv("HTTP_PROXY", " ")), true); err != nil {
		t.Fatalf("blank: %v", err)
	}
	for _, want := range []string{"ADJUTANT_OPENAI_API_KEY_FILE", "ADJUTANT_NATIVE_API_KEY", "ADJUTANT_CREDENTIAL_REF", "ADJUTANT_AUTH_SHARE_DIR", network.ProxyFileEnv, "ALL_PROXY", "FLOW_WORK_ITEM_ID", "ADJUTANT_WEBHOOK_URLS"} {
		found := false
		for _, n := range vsockForbiddenEnv {
			found = found || n == want
		}
		if !found {
			t.Errorf("%s is not refused", want)
		}
	}
}

func TestCheckVsockRunRawURL(t *testing.T) {
	for _, raw := range []string{" vsock://2:8080/v1 ", "vsock://2:8080/v1 ", "\tvsock://2:8080", "vsock://2:8080/v1///", "vsock://2:8080//", "vsock://2:1024/v1"} {
		err := CheckVsockRun(envLookup(vsockEnv("ADJUTANT_OPENAI_BASE_URL", raw)), true)
		if !errors.Is(err, ErrVsockRun) || !errors.Is(err, network.ErrVsockURL) {
			t.Errorf("%q: got %v, want a refused vsock URL", raw, err)
		}
	}
	if err := CheckVsockRun(envLookup(vsockEnv("ADJUTANT_OPENAI_BASE_URL", "vsock://2:8080/v1/")), true); err != nil {
		t.Errorf("one trailing slash: %v", err)
	}
}

func TestCheckVsockRunSingleBaseURL(t *testing.T) {
	for _, other := range []string{"ADJUTANT_NATIVE_BASE_URL", "ADJUTANT_ANTHROPIC_BASE_URL", "ADJUTANT_GOOGLE_BASE_URL"} {
		for _, v := range []string{"https://api.invalid/v1", "vsock://2:1025/v1"} {
			err := CheckVsockRun(envLookup(vsockEnv(other, v)), true)
			if !errors.Is(err, ErrVsockRun) || !strings.Contains(err.Error(), other) {
				t.Errorf("%s=%s: got %v", other, v, err)
			}
		}
		if err := CheckVsockRun(envLookup(vsockEnv(other, "  ")), true); err != nil {
			t.Errorf("%s blank: %v", other, err)
		}
	}
	// The vsock URL in a non-OpenAI variable alongside a TCP OpenAI URL.
	env := map[string]string{"ADJUTANT_NATIVE_BASE_URL": "vsock://2:1025", "ADJUTANT_OPENAI_BASE_URL": "https://api.invalid/v1"}
	if err := CheckVsockRun(envLookup(env), true); !errors.Is(err, ErrVsockRun) {
		t.Errorf("mixed: got %v", err)
	}
}
