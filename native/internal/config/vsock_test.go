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

// envList turns env into os.Environ() form.
func envList(env map[string]string) []string {
	var list []string
	for k, v := range env {
		list = append(list, k+"="+v)
	}
	return list
}

// mixedCase returns name with every other letter in lower case (Https_Proxy).
func mixedCase(name string) string {
	b := []byte(name)
	for i := 1; i < len(b); i += 2 {
		if b[i] >= 'A' && b[i] <= 'Z' {
			b[i] += 'a' - 'A'
		}
	}
	return string(b)
}

func vsockEnv(extra ...string) map[string]string {
	env := map[string]string{
		"ADJUTANT_OPENAI_BASE_URL":   "vsock://2:1025",
		"ADJUTANT_OPENAI_MODEL":      "m",
		"ADJUTANT_MAX_OUTPUT_TOKENS": "4096",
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
	if err := CheckVsockRun(envList(map[string]string{"ADJUTANT_OPENAI_BASE_URL": "https://api.invalid/v1", "HIVE_URL": "x"}), false); err != nil {
		t.Fatalf("non-vsock: %v", err)
	}
	if err := CheckVsockRun(envList(vsockEnv()), true); err != nil {
		t.Fatalf("standalone prompt run: %v", err)
	}
	if err := CheckVsockRun(envList(vsockEnv()), false); !errors.Is(err, ErrVsockRun) {
		t.Fatalf("non-prompt mode: %v", err)
	}
	if err := CheckVsockRun(envList(vsockEnv("ADJUTANT_OPENAI_BASE_URL", "", "ADJUTANT_NATIVE_BASE_URL", "VSOCK://2:1025")), false); !errors.Is(err, ErrVsockRun) {
		t.Fatalf("native variable, upper case: %v", err)
	}
	for _, n := range []string{
		"ADJUTANT_OPENAI_API_KEY", "ADJUTANT_OPENAI_API_KEY_FILE", "ADJUTANT_NATIVE_API_KEY", "ADJUTANT_NATIVE_API_KEY_FILE",
		"ADJUTANT_ANTHROPIC_API_KEY", "ADJUTANT_ANTHROPIC_API_KEY_FILE", "ADJUTANT_GOOGLE_API_KEY", "ADJUTANT_GOOGLE_API_KEY_FILE",
		"ADJUTANT_CREDENTIAL_REF", "ADJUTANT_AUTH_SHARE_DIR", "ADJUTANT_TOOL_CREDENTIALS_DIR", "ADJUTANT_SECRETS_DIR",
		"ADJUTANT_TLS_CERT", "ADJUTANT_TLS_KEY", "ADJUTANT_TLS_CA", "ADJUTANT_OPENAI_TLS_KEY", "ADJUTANT_NATIVE_TLS_CERT",
		"ADJUTANT_ANTHROPIC_TLS_KEY", "ADJUTANT_ANTHROPIC_TLS_CERT", "ADJUTANT_GOOGLE_TLS_CA",
		"ADJUTANT_GIT_REPO", "ADJUTANT_GIT_BRANCH", "ADJUTANT_GIT_TOKEN_FILE", "ADJUTANT_GIT_SSH_KEY_FILE",
		"GIT_ASKPASS", "GIT_SSH_COMMAND", "GIT_SSL_CERT", "GIT_SSL_NO_VERIFY", "GIT_CONFIG_COUNT", "GIT_CONFIG_KEY_0",
		"GH_TOKEN", "GITHUB_TOKEN", "XAI_API_KEY", "XAI_API_KEY_FILE", "OPENAI_API_KEY", "ANTHROPIC_API_KEY", "GOOGLE_API_KEY", "GEMINI_API_KEY",
		"ADJUTANT_WEBHOOK_URLS", "ADJUTANT_WEBHOOK_SECRET_FILE", "ADJUTANT_PROMPT_DONE_HOOK", "ADJUTANT_LOCAL_MODE",
		"ADJUTANT_OPENAI_PLAN_USAGE", "ADJUTANT_AUTH_KEEPER", "ADJUTANT_AUTH_KEEPER_OUT", "ADJUTANT_REMOTE_DEVICES_FILE",
		network.ProxyFileEnv, "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
		"HIVE_URL", "HIVE_TOKEN", "HIVE_TOKEN_FILE", "HIVE_CREDENTIALS_FILE", "HIVE_CLIENT_CERT", "HIVE_CLIENT_KEY",
		"FLOW_URL", "FLOW_WORK_ITEM_ID", "FLOW_TOKEN", "SHARKFIN_URL", "SHARKFIN_DAEMON", "COMBINE_URL",
		"NEXUS_DEVICE_ADB", "NEXUS_DEVICE_SERIAL", "NEXUS_DEVICE_BROWSER", "NEXUS_CLIENT_KEY", "ALLOT_TOKEN_FILE",
	} {
		for _, n := range []string{n, strings.ToLower(n), mixedCase(n)} {
			err := CheckVsockRun(envList(vsockEnv(n, "secret-value")), true)
			if !errors.Is(err, ErrVsockRun) || !strings.Contains(err.Error(), n) {
				t.Errorf("%s: %v", n, err)
			} else if strings.Contains(err.Error(), "secret-value") {
				t.Errorf("%s: error holds the value", n)
			}
		}
	}
	// Settings that only shape the run stay allowed.
	for _, n := range []string{"ADJUTANT_OPENAI_MODEL", "ADJUTANT_HARNESS", "ADJUTANT_WORKSPACE", "ADJUTANT_STATE_DIR", "ADJUTANT_TURN_TOTAL_TOKENS", "ADJUTANT_REASONING_BUDGET_TOKENS", "PATH", "HOME"} {
		if err := CheckVsockRun(envList(vsockEnv(n, "1")), true); err != nil {
			t.Errorf("%s: %v", n, err)
		}
	}
	// Blank values do not count.
	if err := CheckVsockRun(envList(vsockEnv("HTTP_PROXY", " ")), true); err != nil {
		t.Fatalf("blank: %v", err)
	}
}

func TestCheckVsockRunRawURL(t *testing.T) {
	for _, raw := range []string{" vsock://2:8080/v1 ", "vsock://2:8080/v1 ", "\tvsock://2:8080", "vsock://2:8080/v1///", "vsock://2:8080//", "vsock://2:1024/v1"} {
		err := CheckVsockRun(envList(vsockEnv("ADJUTANT_OPENAI_BASE_URL", raw)), true)
		if !errors.Is(err, ErrVsockRun) || !errors.Is(err, network.ErrVsockURL) {
			t.Errorf("%q: got %v, want a refused vsock URL", raw, err)
		}
	}
	if err := CheckVsockRun(envList(vsockEnv("ADJUTANT_OPENAI_BASE_URL", "vsock://2:8080/v1/")), true); err != nil {
		t.Errorf("one trailing slash: %v", err)
	}
}

func TestCheckVsockRunSingleBaseURL(t *testing.T) {
	for _, other := range []string{"ADJUTANT_NATIVE_BASE_URL", "ADJUTANT_ANTHROPIC_BASE_URL", "ADJUTANT_GOOGLE_BASE_URL"} {
		for _, v := range []string{"https://api.invalid/v1", "vsock://2:1025/v1"} {
			err := CheckVsockRun(envList(vsockEnv(other, v)), true)
			if !errors.Is(err, ErrVsockRun) || !strings.Contains(err.Error(), other) {
				t.Errorf("%s=%s: got %v", other, v, err)
			}
		}
		if err := CheckVsockRun(envList(vsockEnv(other, "  ")), true); err != nil {
			t.Errorf("%s blank: %v", other, err)
		}
	}
	// Mixed-case proxy names count too.
	if err := CheckVsockRun(envList(vsockEnv("Https_Proxy", "http://127.0.0.1:9")), true); !errors.Is(err, ErrVsockRun) {
		t.Errorf("Https_Proxy: got %v", err)
	}
	// The vsock URL in a non-OpenAI variable alongside a TCP OpenAI URL.
	env := map[string]string{"ADJUTANT_NATIVE_BASE_URL": "vsock://2:1025", "ADJUTANT_OPENAI_BASE_URL": "https://api.invalid/v1"}
	if err := CheckVsockRun(envList(env), true); !errors.Is(err, ErrVsockRun) {
		t.Errorf("mixed: got %v", err)
	}
}

func TestLoadVsockOutputCap(t *testing.T) {
	cfg, err := LoadFromLookup(envLookup(vsockEnv()))
	if err != nil || cfg.MaxOutputTokens != 4096 {
		t.Fatalf("cap %d, %v", cfg.MaxOutputTokens, err)
	}
	if _, err := LoadFromLookup(envLookup(vsockEnv("ADJUTANT_MAX_OUTPUT_TOKENS", ""))); !errors.Is(err, ErrVsockRun) {
		t.Errorf("no cap: %v", err)
	}
	for _, v := range []string{"0", "-1", "abc", "1.5"} {
		if _, err := LoadFromLookup(envLookup(vsockEnv("ADJUTANT_MAX_OUTPUT_TOKENS", v))); err == nil {
			t.Errorf("cap %q accepted", v)
		}
	}
	if _, err := LoadFromLookup(envLookup(vsockEnv("ADJUTANT_EXTRA_BODY", `{"foo":1}`))); !errors.Is(err, ErrVsockRun) {
		t.Errorf("extra body: %v", err)
	}
}
