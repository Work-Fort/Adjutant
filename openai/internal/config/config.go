// SPDX-License-Identifier: Apache-2.0

package config

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Work-Fort/Adjutant/openai/internal/hook"
)

// TLSConfig holds optional PEM paths for TLS server verification and mTLS client auth.
type TLSConfig struct {
	CertFile string
	KeyFile  string
	CAFile   string
}

// Enabled reports whether any TLS override or client certificate is configured.
func (t TLSConfig) Enabled() bool {
	return t.CertFile != "" || t.KeyFile != "" || t.CAFile != ""
}

// BuildTLSConfig builds a *tls.Config enforcing TLS 1.3 from PEM paths.
func BuildTLSConfig(t TLSConfig) (*tls.Config, error) {
	if (t.CertFile == "") != (t.KeyFile == "") {
		return nil, errors.New("both TLS cert and key files must be set together")
	}

	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS13,
	}

	if t.CertFile != "" {
		cert, err := tls.LoadX509KeyPair(t.CertFile, t.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("load client TLS keypair: %w", err)
		}
		tlsCfg.Certificates = []tls.Certificate{cert}
	}

	if t.CAFile != "" {
		caPEM, err := os.ReadFile(t.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read CA bundle: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, fmt.Errorf("parse CA bundle %s: no certificates found", t.CAFile)
		}
		tlsCfg.RootCAs = pool
	}

	return tlsCfg, nil
}

// Config holds all runtime configuration for adjutant-openai.
type Config struct {
	OpenAIBaseURL string
	OpenAIModel   string
	OpenAIAPIKey  string
	OpenAITLS     TLSConfig

	HiveURL            string
	HiveToken          string
	HiveTLS            TLSConfig
	HiveRetryAttempts  int
	HiveRetryInterval  time.Duration
	HiveMemoryMaxBytes int
	ExpectedRuntime    string

	SharkfinBin       string
	SharkfinHandle    string
	SharkfinHandleSet bool
	WatchBurst        time.Duration
	PreemptGrace      time.Duration
	AgentName         string

	StateDir         string
	Workspace        string
	BootstrapFile    string
	BootstrapFileSet bool

	GitRepo       string
	GitBranch     string
	GitSSHKeyFile string
	GitTokenFile  string

	ContextWindow                int
	CompactThreshold             float64
	ReasoningBudgetTokens        int
	CompactReasoningBudgetTokens int
	CompactMaxBytes              int
	MaxTurns                     int
	BashTimeout                  time.Duration
	BashMaxOutputBytes           int

	// ToolsDir is the shared tools volume (ADJUTANT_TOOLS_DIR).
	ToolsDir string
	// PromptDoneHook is the resolved post-turn hook executable ("" = disabled);
	// see hook.ResolvePromptDoneHook for ADJUTANT_PROMPT_DONE_HOOK precedence.
	PromptDoneHook    string
	PromptDoneArgs    []string
	PromptDoneTimeout time.Duration
}

// Load reads Config from the process environment.
func Load() (Config, error) {
	return LoadFromLookup(os.LookupEnv)
}

// LoadFromEnv reads Config using the supplied environment lookup function.
func LoadFromEnv(getenv func(string) string) (Config, error) {
	return LoadFromLookup(func(k string) (string, bool) {
		v := getenv(k)
		return v, v != ""
	})
}

// LoadFromLookup reads Config while distinguishing unset variables from explicit empty values.
func LoadFromLookup(lookup func(string) (string, bool)) (Config, error) {
	getenv := func(k string) string {
		v, _ := lookup(k)
		return v
	}
	fallbackTLS := TLSConfig{
		CertFile: strings.TrimSpace(getenv("ADJUTANT_TLS_CERT")),
		KeyFile:  strings.TrimSpace(getenv("ADJUTANT_TLS_KEY")),
		CAFile:   strings.TrimSpace(getenv("ADJUTANT_TLS_CA")),
	}

	openAIKey, err := resolveSecret(getenv("ADJUTANT_OPENAI_API_KEY_FILE"), getenv("ADJUTANT_OPENAI_API_KEY"))
	if err != nil {
		return Config{}, fmt.Errorf("openai api key: %w", err)
	}

	hiveToken, err := resolveSecret(getenv("HIVE_TOKEN_FILE"), getenv("HIVE_TOKEN"))
	if err != nil {
		return Config{}, fmt.Errorf("hive token: %w", err)
	}

	toolsDir := envString(getenv, "ADJUTANT_TOOLS_DIR", "/opt/workfort/tools")
	rawHandle, handleSet := lookup("ADJUTANT_SHARKFIN_HANDLE")
	cfg := Config{
		OpenAIBaseURL: strings.TrimRight(strings.TrimSpace(getenv("ADJUTANT_OPENAI_BASE_URL")), "/"),
		OpenAIModel:   strings.TrimSpace(getenv("ADJUTANT_OPENAI_MODEL")),
		OpenAIAPIKey:  openAIKey,
		OpenAITLS: mergeTLS(TLSConfig{
			CertFile: strings.TrimSpace(getenv("ADJUTANT_OPENAI_TLS_CERT")),
			KeyFile:  strings.TrimSpace(getenv("ADJUTANT_OPENAI_TLS_KEY")),
			CAFile:   strings.TrimSpace(getenv("ADJUTANT_OPENAI_TLS_CA")),
		}, fallbackTLS),

		HiveURL:   strings.TrimRight(strings.TrimSpace(getenv("HIVE_URL")), "/"),
		HiveToken: hiveToken,
		HiveTLS: mergeTLS(TLSConfig{
			CertFile: strings.TrimSpace(getenv("HIVE_CLIENT_CERT")),
			KeyFile:  strings.TrimSpace(getenv("HIVE_CLIENT_KEY")),
			CAFile:   strings.TrimSpace(getenv("HIVE_CA_CERT")),
		}, fallbackTLS),
		HiveRetryAttempts:  envInt(getenv, "ADJUTANT_HIVE_RETRY_ATTEMPTS", 10),
		HiveRetryInterval:  envDuration(getenv, "ADJUTANT_HIVE_RETRY_INTERVAL", 2*time.Second),
		HiveMemoryMaxBytes: envInt(getenv, "ADJUTANT_HIVE_MEMORY_MAX_BYTES", 16384),
		ExpectedRuntime:    envString(getenv, "ADJUTANT_EXPECTED_RUNTIME", "openai"),

		SharkfinBin:       envString(getenv, "ADJUTANT_SHARKFIN_BIN", "sharkfin"),
		SharkfinHandle:    strings.TrimSpace(rawHandle),
		SharkfinHandleSet: handleSet,
		WatchBurst:        envDuration(getenv, "ADJUTANT_WATCH_BURST", 3*time.Second),
		PreemptGrace:      envDuration(getenv, "ADJUTANT_PREEMPT_GRACE", 15*time.Second),
		AgentName:         envString(getenv, "ADJUTANT_AGENT_NAME", "adjutant-openai"),

		StateDir:         envString(getenv, "ADJUTANT_STATE_DIR", "/state"),
		Workspace:        envString(getenv, "ADJUTANT_WORKSPACE", "/workspace"),
		BootstrapFile:    envString(getenv, "ADJUTANT_BOOTSTRAP_FILE", "/etc/adjutant/bootstrap.md"),
		BootstrapFileSet: strings.TrimSpace(getenv("ADJUTANT_BOOTSTRAP_FILE")) != "",

		GitRepo:       strings.TrimSpace(getenv("ADJUTANT_GIT_REPO")),
		GitBranch:     strings.TrimSpace(getenv("ADJUTANT_GIT_BRANCH")),
		GitSSHKeyFile: strings.TrimSpace(getenv("ADJUTANT_GIT_SSH_KEY_FILE")),
		GitTokenFile:  strings.TrimSpace(getenv("ADJUTANT_GIT_TOKEN_FILE")),

		ContextWindow:                envInt(getenv, "ADJUTANT_CONTEXT_WINDOW", 102400),
		CompactThreshold:             envFloat(getenv, "ADJUTANT_COMPACT_THRESHOLD", 0.75),
		ReasoningBudgetTokens:        envInt(getenv, "ADJUTANT_REASONING_BUDGET_TOKENS", 4096),
		CompactReasoningBudgetTokens: envInt(getenv, "ADJUTANT_COMPACT_REASONING_BUDGET_TOKENS", 512),
		CompactMaxBytes:              envInt(getenv, "ADJUTANT_COMPACT_MAX_BYTES", 8192),
		MaxTurns:                     envInt(getenv, "ADJUTANT_MAX_TURNS", 50),
		BashTimeout:                  envDuration(getenv, "ADJUTANT_BASH_TIMEOUT", 120*time.Second),
		BashMaxOutputBytes:           envInt(getenv, "ADJUTANT_BASH_MAX_OUTPUT_BYTES", 32768),

		ToolsDir:          toolsDir,
		PromptDoneHook:    hook.ResolvePromptDoneHook(getenv("ADJUTANT_PROMPT_DONE_HOOK"), getenv("ALLOT_HUB_URL"), toolsDir),
		PromptDoneArgs:    strings.Fields(strings.TrimSpace(getenv("ADJUTANT_PROMPT_DONE_ARGS"))),
		PromptDoneTimeout: envDuration(getenv, "ADJUTANT_PROMPT_DONE_TIMEOUT", hook.DefaultTimeout),
	}

	if cfg.OpenAIBaseURL == "" {
		return Config{}, errors.New("ADJUTANT_OPENAI_BASE_URL is required")
	}
	if cfg.HiveURL == "" && cfg.OpenAIModel == "" {
		return Config{}, errors.New("ADJUTANT_OPENAI_MODEL is required when HIVE_URL is unset")
	}
	if cfg.CompactThreshold <= 0 || cfg.CompactThreshold > 1 {
		return Config{}, fmt.Errorf("ADJUTANT_COMPACT_THRESHOLD must be in (0, 1], got %v", cfg.CompactThreshold)
	}
	if cfg.ContextWindow <= 0 {
		return Config{}, fmt.Errorf("ADJUTANT_CONTEXT_WINDOW must be positive, got %d", cfg.ContextWindow)
	}
	return cfg, nil
}

// ReadSecretFile reads a secret from disk and trims surrounding whitespace.
func ReadSecretFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	val := strings.TrimSpace(string(data))
	if val == "" {
		return "", fmt.Errorf("secret file %s is empty", path)
	}
	return val, nil
}

func resolveSecret(filePath, direct string) (string, error) {
	filePath = strings.TrimSpace(filePath)
	if filePath != "" {
		return ReadSecretFile(filePath)
	}
	return strings.TrimSpace(direct), nil
}

func mergeTLS(primary, fallback TLSConfig) TLSConfig {
	if primary.CertFile == "" {
		primary.CertFile = fallback.CertFile
	}
	if primary.KeyFile == "" {
		primary.KeyFile = fallback.KeyFile
	}
	if primary.CAFile == "" {
		primary.CAFile = fallback.CAFile
	}
	return primary
}

func envString(getenv func(string) string, key, def string) string {
	if v := strings.TrimSpace(getenv(key)); v != "" {
		return v
	}
	return def
}

func envInt(getenv func(string) string, key string, def int) int {
	v := strings.TrimSpace(getenv(key))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}

func envFloat(getenv func(string) string, key string, def float64) float64 {
	v := strings.TrimSpace(getenv(key))
	if v == "" {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return def
	}
	return f
}

func envDuration(getenv func(string) string, key string, def time.Duration) time.Duration {
	v := strings.TrimSpace(getenv(key))
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return def
	}
	return d
}
