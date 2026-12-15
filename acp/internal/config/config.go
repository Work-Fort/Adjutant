// SPDX-License-Identifier: Apache-2.0

package config

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/acpclient"
	"github.com/Work-Fort/Adjutant/acp/internal/drain"
	"github.com/Work-Fort/Adjutant/acp/internal/hook"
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

// Config holds runtime configuration for adjutant-acp.
type Config struct {
	ACPBin    string
	ACPArgs   []string
	ACPMode   string
	ToolsDir  string
	AgentName string

	StateDir                 string
	GeminiDir                string
	GeminiTokenFile          string
	ClaudeConfigDir          string
	ClaudeCredentialsFile    string
	ClaudeCodeExecutable     string
	AnthropicAPIKey          string
	AuthSentinel             string
	AuthPollInterval         time.Duration
	AuthKeeper               bool
	AuthKeeperInterval       time.Duration
	AuthKeeperRefreshLead    time.Duration
	AuthKeeperRefreshTimeout time.Duration
	AuthKeeperOutputMode     os.FileMode
	AuthKeeperClaudeOut      string
	AuthKeeperClaudeArgs     []string

	Workspace     string
	BootstrapFile string

	SharkfinBin          string
	SharkfinHandle       string
	SharkfinHandleSet    bool
	WatchBurst           time.Duration
	PromptTimeout        time.Duration
	IdleTurnTimeout      time.Duration
	BashDefaultTimeoutMS int
	BashMaxTimeoutMS     int
	PreemptGrace         time.Duration

	// SelfTurnQuiet ends a turn the agent started by itself after this much
	// silence, if the agent does not report its end.
	SelfTurnQuiet time.Duration
	// DrainSocket is the `adjutant drain` control socket; DrainIdleTimeout ends
	// a drain that was not followed by a stop (<= 0 disables).
	DrainSocket      string
	DrainIdleTimeout time.Duration
	// HandoffTimeout bounds the turn that saves a handoff note during a drain
	// (<= 0 disables the turn).
	HandoffTimeout time.Duration

	GitRepo       string
	GitBranch     string
	GitSSHKeyFile string
	GitTokenFile  string

	HiveURL            string
	HiveToken          string
	HiveTLS            TLSConfig
	HiveRetryAttempts  int
	HiveRetryInterval  time.Duration
	HiveMemoryMaxBytes int
	// ExpectedRuntime is the explicit ADJUTANT_EXPECTED_RUNTIME, or "acp" when
	// unset. Use ExpectedRuntimes for the actual Hive runtime check.
	ExpectedRuntime string
	// ExpectedRuntimes is the set of Hive agent runtimes accepted at boot. An
	// explicit ADJUTANT_EXPECTED_RUNTIME yields exactly that runtime; otherwise
	// "acp" plus the runtimes native to ACPMode (see DefaultExpectedRuntimes).
	ExpectedRuntimes []string

	// PromptDoneHook is the resolved post-turn hook executable ("" = disabled);
	// see hook.ResolvePromptDoneHook for ADJUTANT_PROMPT_DONE_HOOK precedence.
	PromptDoneHook    string
	PromptDoneArgs    []string
	PromptDoneTimeout time.Duration

	// FlowWorkItemID enables one-shot ephemeral worker mode when non-empty
	// (FLOW_WORK_ITEM_ID, overridden by --work-item).
	FlowWorkItemID    string
	FlowInstanceID    string
	FlowBin           string
	WorkerTimeout     time.Duration
	WorkerTaskWait    time.Duration
	FlowRetryAttempts int
	FlowRetryInterval time.Duration
}

// WorkerMode reports whether the runner should execute a single Flow work item and exit.
func (c Config) WorkerMode() bool {
	return c.FlowWorkItemID != ""
}

// ApplyWorkerOverrides applies --work-item / --flow-instance flag values over env.
func (c *Config) ApplyWorkerOverrides(workItem, instance string) {
	if v := strings.TrimSpace(workItem); v != "" {
		c.FlowWorkItemID = v
	}
	if v := strings.TrimSpace(instance); v != "" {
		c.FlowInstanceID = v
	}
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

	hiveToken, err := resolveSecret(getenv("HIVE_TOKEN_FILE"), getenv("HIVE_TOKEN"))
	if err != nil {
		return Config{}, fmt.Errorf("hive token: %w", err)
	}

	anthropicAPIKey, err := resolveSecret(getenv("ANTHROPIC_API_KEY_FILE"), getenv("ANTHROPIC_API_KEY"))
	if err != nil {
		return Config{}, fmt.Errorf("anthropic api key: %w", err)
	}
	if strings.HasPrefix(anthropicAPIKey, "sk-ant-oat") {
		return Config{}, errors.New("ANTHROPIC_API_KEY holds a Claude subscription OAuth token (sk-ant-oat...); provide a Console API key or use CLAUDE_CONFIG_DIR /login instead")
	}

	stateDir := envString(getenv, "ADJUTANT_STATE_DIR", "/state")
	toolsDir := envString(getenv, "ADJUTANT_TOOLS_DIR", "/opt/workfort/tools")
	acpMode := envString(getenv, "ADJUTANT_ACP_MODE", "agy")
	authKeeper := envBool(getenv, "ADJUTANT_AUTH_KEEPER")
	agentName := envString(getenv, "ADJUTANT_AGENT_NAME", "adjutant-acp")
	geminiDir := envString(getenv, "ADJUTANT_GEMINI_DIR", filepath.Join(stateDir, "gemini"))
	geminiTokenFile := strings.TrimSpace(getenv("ADJUTANT_GEMINI_TOKEN_FILE"))
	claudeConfigDir := envString(getenv, "ADJUTANT_CLAUDE_CONFIG_DIR", filepath.Join(stateDir, "claude"))
	claudeCredentialsFile := strings.TrimSpace(getenv("ADJUTANT_CLAUDE_CREDENTIALS_FILE"))

	claudeExec := strings.TrimSpace(getenv("CLAUDE_CODE_EXECUTABLE"))
	if claudeExec == "" && (isClaudeACPMode(acpMode) || authKeeper) {
		fallback := ""
		if authKeeper {
			fallback = "claude"
		}
		claudeExec = resolveToolsBinary(toolsDir, "claude", fallback)
	}

	acpBin := strings.TrimSpace(getenv("ADJUTANT_ACP_BIN"))
	if acpBin == "" {
		if isClaudeACPMode(acpMode) {
			acpBin = resolveToolsBinary(toolsDir, "claude-agent-acp", "/usr/local/bin/claude-agent-acp")
		} else {
			acpBin = resolveToolsBinary(toolsDir, "agy", "/usr/local/bin/agy")
		}
	}

	rawArgs := strings.Fields(strings.TrimSpace(getenv("ADJUTANT_ACP_ARGS")))
	if len(rawArgs) == 0 && acpMode == "agy" {
		rawArgs = []string{
			"acp",
			"--stdio",
			"--gemini-dir", geminiDir,
			"--dangerously-skip-permissions",
			"--disable-telemetry",
		}
	}

	authSentinel := strings.TrimSpace(getenv("ADJUTANT_AUTH_SENTINEL"))
	if authSentinel == "" {
		switch {
		case acpMode == "agy":
			if geminiTokenFile != "" {
				authSentinel = geminiTokenFile
			} else {
				authSentinel = filepath.Join(geminiDir, "antigravity-cli", "antigravity-oauth-token")
			}
		case isClaudeACPMode(acpMode) && anthropicAPIKey == "":
			if claudeCredentialsFile != "" {
				authSentinel = claudeCredentialsFile
			} else {
				authSentinel = filepath.Join(claudeConfigDir, ".credentials.json")
			}
		}
	}

	authKeeperClaudeOut := strings.TrimSpace(getenv("ADJUTANT_AUTH_KEEPER_CLAUDE_OUT"))
	if authKeeperClaudeOut == "" {
		authKeeperClaudeOut = claudeCredentialsFile
	}
	authKeeperClaudeArgs := strings.Fields(strings.TrimSpace(getenv("ADJUTANT_AUTH_KEEPER_CLAUDE_ARGS")))

	rawHandle, handleSet := lookup("ADJUTANT_SHARKFIN_HANDLE")
	cfg := Config{
		ACPBin:    acpBin,
		ACPArgs:   rawArgs,
		ACPMode:   acpMode,
		ToolsDir:  toolsDir,
		AgentName: agentName,

		StateDir:                 stateDir,
		GeminiDir:                geminiDir,
		GeminiTokenFile:          geminiTokenFile,
		ClaudeConfigDir:          claudeConfigDir,
		ClaudeCredentialsFile:    claudeCredentialsFile,
		ClaudeCodeExecutable:     claudeExec,
		AnthropicAPIKey:          anthropicAPIKey,
		AuthSentinel:             authSentinel,
		AuthPollInterval:         envDuration(getenv, "ADJUTANT_AUTH_POLL_INTERVAL", 5*time.Second),
		AuthKeeper:               authKeeper,
		AuthKeeperInterval:       envDuration(getenv, "ADJUTANT_AUTH_KEEPER_INTERVAL", 15*time.Second),
		AuthKeeperRefreshLead:    envDuration(getenv, "ADJUTANT_AUTH_KEEPER_REFRESH_LEAD", 5*time.Minute),
		AuthKeeperRefreshTimeout: envDuration(getenv, "ADJUTANT_AUTH_KEEPER_REFRESH_TIMEOUT", 2*time.Minute),
		AuthKeeperOutputMode:     envFileMode(getenv, "ADJUTANT_AUTH_KEEPER_OUTPUT_MODE", 0o600),
		AuthKeeperClaudeOut:      authKeeperClaudeOut,
		AuthKeeperClaudeArgs:     authKeeperClaudeArgs,

		Workspace:     envString(getenv, "ADJUTANT_WORKSPACE", "/workspace"),
		BootstrapFile: envString(getenv, "ADJUTANT_BOOTSTRAP_FILE", "/etc/adjutant/bootstrap.md"),

		SharkfinBin:          envString(getenv, "ADJUTANT_SHARKFIN_BIN", "sharkfin"),
		SharkfinHandle:       strings.TrimSpace(rawHandle),
		SharkfinHandleSet:    handleSet,
		WatchBurst:           envDuration(getenv, "ADJUTANT_WATCH_BURST", 3*time.Second),
		PromptTimeout:        envDuration(getenv, "ADJUTANT_PROMPT_TIMEOUT", 15*time.Minute),
		IdleTurnTimeout:      envDuration(getenv, "ADJUTANT_IDLE_TURN_TIMEOUT", 5*time.Minute),
		BashDefaultTimeoutMS: envInt(getenv, "ADJUTANT_BASH_DEFAULT_TIMEOUT_MS", 120000),
		BashMaxTimeoutMS:     envInt(getenv, "ADJUTANT_BASH_MAX_TIMEOUT_MS", 300000),
		PreemptGrace:         envDuration(getenv, "ADJUTANT_PREEMPT_GRACE", 15*time.Second),

		DrainSocket:      drain.SocketPath(getenv),
		SelfTurnQuiet:    envDuration(getenv, "ADJUTANT_SELF_TURN_QUIET", acpclient.DefaultSelfTurnQuiet),
		DrainIdleTimeout: envDuration(getenv, "ADJUTANT_DRAIN_IDLE_TIMEOUT", drain.DefaultIdleTimeout),
		HandoffTimeout:   envDuration(getenv, "ADJUTANT_HANDOFF_TIMEOUT", 2*time.Minute),

		GitRepo:       strings.TrimSpace(getenv("ADJUTANT_GIT_REPO")),
		GitBranch:     strings.TrimSpace(getenv("ADJUTANT_GIT_BRANCH")),
		GitSSHKeyFile: strings.TrimSpace(getenv("ADJUTANT_GIT_SSH_KEY_FILE")),
		GitTokenFile:  strings.TrimSpace(getenv("ADJUTANT_GIT_TOKEN_FILE")),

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
		ExpectedRuntime:    envString(getenv, "ADJUTANT_EXPECTED_RUNTIME", "acp"),
		ExpectedRuntimes:   expectedRuntimes(getenv("ADJUTANT_EXPECTED_RUNTIME"), acpMode),

		PromptDoneHook:    hook.ResolvePromptDoneHook(getenv("ADJUTANT_PROMPT_DONE_HOOK"), getenv("ALLOT_HUB_URL"), toolsDir),
		PromptDoneArgs:    strings.Fields(strings.TrimSpace(getenv("ADJUTANT_PROMPT_DONE_ARGS"))),
		PromptDoneTimeout: envDuration(getenv, "ADJUTANT_PROMPT_DONE_TIMEOUT", hook.DefaultTimeout),

		FlowWorkItemID:    strings.TrimSpace(getenv("FLOW_WORK_ITEM_ID")),
		FlowInstanceID:    strings.TrimSpace(getenv("FLOW_INSTANCE_ID")),
		FlowBin:           envString(getenv, "ADJUTANT_FLOW_BIN", "flow"),
		WorkerTimeout:     envDuration(getenv, "ADJUTANT_WORKER_TIMEOUT", 45*time.Minute),
		WorkerTaskWait:    envDuration(getenv, "ADJUTANT_WORKER_TASK_WAIT", 10*time.Minute),
		FlowRetryAttempts: envInt(getenv, "ADJUTANT_FLOW_RETRY_ATTEMPTS", 5),
		FlowRetryInterval: envDuration(getenv, "ADJUTANT_FLOW_RETRY_INTERVAL", 2*time.Second),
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

func resolveToolsBinary(toolsDir, binName, fallback string) string {
	candidate := filepath.Join(toolsDir, "bin", binName)
	if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
		return candidate
	}
	return fallback
}

// DefaultExpectedRuntimes returns the Hive runtimes adjutant-acp accepts when
// ADJUTANT_EXPECTED_RUNTIME is unset: "acp" plus the runtime names native to
// mode, so Hive records may name the concrete agent (e.g. "agy" for Neon leads).
func DefaultExpectedRuntimes(mode string) []string {
	switch {
	case mode == "agy":
		return []string{"acp", "agy", "antigravity"}
	case isClaudeACPMode(mode):
		return []string{"acp", "claude", "claude-agent-acp"}
	default:
		return []string{"acp"}
	}
}

func expectedRuntimes(explicit, mode string) []string {
	if v := strings.TrimSpace(explicit); v != "" {
		return []string{v}
	}
	return DefaultExpectedRuntimes(mode)
}

func isClaudeACPMode(mode string) bool {
	return mode == "claude" || mode == "claude-agent-acp"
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

func envBool(getenv func(string) string, key string) bool {
	switch strings.ToLower(strings.TrimSpace(getenv(key))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func envFileMode(getenv func(string) string, key string, def os.FileMode) os.FileMode {
	v := strings.TrimSpace(getenv(key))
	if v == "" {
		return def
	}
	parsed, err := strconv.ParseUint(v, 8, 32)
	if err != nil || parsed == 0 {
		return def
	}
	return os.FileMode(parsed)
}
