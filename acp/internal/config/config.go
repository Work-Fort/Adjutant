// SPDX-License-Identifier: Apache-2.0

package config

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/acpclient"
	"github.com/Work-Fort/Adjutant/acp/internal/clientcert"
	"github.com/Work-Fort/Adjutant/acp/internal/drain"
	"github.com/Work-Fort/Adjutant/acp/internal/hook"
	"github.com/Work-Fort/Adjutant/acp/internal/livez"
	"github.com/Work-Fort/Adjutant/acp/internal/toolfs"
	"github.com/Work-Fort/Adjutant/acp/internal/webhook"
	"github.com/Work-Fort/Adjutant/acp/internal/worker"
	"github.com/Work-Fort/Adjutant/acp/internal/workrecord"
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
		getCert, err := clientcert.GetClientCertificate(t.CertFile, t.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("load client TLS keypair: %w", err)
		}
		tlsCfg.GetClientCertificate = getCert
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
	// AgentNameSet reports an explicit ADJUTANT_AGENT_NAME; Hive's agent
	// display name then never replaces it in the prompt_done hook.
	AgentNameSet bool

	// Account, Model and ProfileRevision come from the Hive profile applied by
	// ApplyProfile. Without a profile they are empty and the agent takes its
	// model from its own environment and settings.
	Account string
	// AllotAccount and AllotProvider are the profile's Allot slugs
	// (allot_account, allot_provider) for the prompt_done hook; "" if unset.
	AllotAccount    string
	AllotProvider   string
	Model           string
	ProfileRevision int64
	// Provider is the model provider shown in Sharkfin; "" if unknown.
	Provider string
	// ClaudeContextWindow is Hive's settings.context_window for Claude Code,
	// as its auto-compact window; 0 without one. Raised: it was below
	// Claude Code's minimum.
	ClaudeContextWindow       int
	ClaudeContextWindowRaised bool
	// ClaudeCodeVersion is the Claude Code version that Hive's
	// settings.claude_code_version pins and that runs from
	// <ToolsDir>/versions/<ver>; "" runs the promoted default in <ToolsDir>/bin.
	ClaudeCodeVersion string
	// ClaudeCodeVersionNote says why the profile's claude_code_version is not
	// used (not installed, not a plain version string); "" if nothing is wrong.
	ClaudeCodeVersionNote string
	// claudeCodePin is the profile's claude_code_version when it is a plain
	// version string, installed or not; claudeCodePinNote says why a value is
	// not one.
	claudeCodePin, claudeCodePinNote string
	// FromProfile reports that ApplyProfile applied a profile.
	FromProfile bool
	// Dispatched reports that the profile of this worker comes from
	// ADJUTANT_DISPATCH_PROFILE_JSON: the runtime of its Hive agent record then
	// does not matter, and Hive's profile is never applied.
	Dispatched bool
	// SingleRun reports that the agent's transcript folders were proven to be
	// of this Flow worker run alone when the runner started. The runner sets
	// it once, never from the environment alone.
	SingleRun bool
	// AuthShareDir holds one credential folder per Hive credential_ref.
	AuthShareDir string
	// SecretsDir (ADJUTANT_SECRETS_DIR) holds one secret file per Hive
	// credential_ref for harnesses whose credential is a single token
	// (copilot). `adjutant drain --status --json` reports only its entry
	// names, as secret_refs.
	SecretsDir string
	// ProfileRetryInterval is the first delay between attempts to apply a
	// profile that cannot be used.
	ProfileRetryInterval time.Duration
	// NoticeChannel is the Sharkfin channel for such failures ("" = derived
	// from the agent's identity, "none" = no notices).
	NoticeChannel string

	explicit explicitAgent

	StateDir              string
	GeminiDir             string
	GeminiTokenFile       string
	ClaudeConfigDir       string
	ClaudeCredentialsFile string
	ClaudeCodeExecutable  string
	AnthropicAPIKey       string
	// CopilotConfigDir is the Copilot CLI's COPILOT_HOME.
	CopilotConfigDir string
	// CopilotGitHubTokenFile holds the GitHub token of the Copilot CLI. It is
	// read for each session, so a rotated token is used. It takes precedence
	// over CopilotGitHubToken.
	CopilotGitHubTokenFile string
	copilotRef             string // validated profile ref; the selected file may change between sessions
	// CopilotGitHubToken is the token from COPILOT_GITHUB_TOKEN.
	CopilotGitHubToken string
	// CopilotAvailableTools and CopilotExcludedTools are passed to the Copilot
	// CLI as --available-tools and --excluded-tools ("" = not passed).
	CopilotAvailableTools string
	CopilotExcludedTools  string
	// GrokConfigDir is the Grok Build CLI's GROK_HOME.
	GrokConfigDir string
	// GrokAuthFile is the shared auth.json that is copied to GrokAuthPath, like
	// GeminiTokenFile for agy.
	GrokAuthFile string
	// XAIAPIKey is XAI_API_KEY in grok mode without a profile and without a
	// GrokAuthFile: a subscription sign-in never gets an API key beside it.
	XAIAPIKey string
	// grokExec is GROK_EXECUTABLE, grokPath the grok in PATH.
	grokExec, grokPath string

	AuthSentinel             string
	AuthPollInterval         time.Duration
	AuthKeeper               bool
	AuthKeeperInterval       time.Duration
	AuthKeeperRefreshLead    time.Duration
	AuthKeeperRefreshTimeout time.Duration
	AuthKeeperOutputMode     os.FileMode
	AuthKeeperClaudeOut      string
	// AuthKeeperShareDir (ADJUTANT_AUTH_KEEPER_SHARE_DIR) switches on the
	// several-account sign-in keeper: <dir>/<credential_ref>/ per account.
	AuthKeeperShareDir string
	// AuthKeeperPoll is the time between asks of Hive for sign-ins (5 s).
	AuthKeeperPoll       time.Duration
	AuthKeeperClaudeArgs []string
	// ModelAccounts (ADJUTANT_ACCOUNT, comma-separated) are the Hive accounts
	// whose models the auth keeper reports.
	ModelAccounts []string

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
	// HealthAddr is the listen address of the /livez endpoint ("" = none).
	HealthAddr string
	// HandoffTimeout bounds the turn that saves a handoff note during a drain
	// (<= 0 disables the turn).
	HandoffTimeout time.Duration
	// SessionStartTimeout bounds each step of an agent session start
	// (initialize, session/new, the model setting) on its own. A value <= 0
	// falls back to DefaultSessionStartTimeout.
	SessionStartTimeout time.Duration

	// Schedules (`adjutant cron`): how many may exist (<= 0 disables them),
	// shortest time between two firings of one, and prompt size.
	CronMaxSchedules   int
	CronMinInterval    time.Duration
	CronMaxPromptBytes int

	// RecentMessagesMax and RecentMessagesMaxBytes limit the list of recent
	// Sharkfin messages in the first turn of a new session after a restart
	// (<= 0 disables it).
	RecentMessagesMax      int
	RecentMessagesMaxBytes int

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
	// HiveTeamMemoryMaxBytes caps inline team memory, separately from agent memory.
	HiveTeamMemoryMaxBytes int
	// HiveOrgMemoryMaxBytes and HiveProjectMemoryMaxBytes cap inline
	// organization and project memory, each with its own budget.
	HiveOrgMemoryMaxBytes     int
	HiveProjectMemoryMaxBytes int
	// ExpectedRuntime is the explicit ADJUTANT_EXPECTED_RUNTIME, or "acp" when
	// unset. Use ExpectedRuntimes for the actual Hive runtime check.
	ExpectedRuntime string
	// ExpectedRuntimes is the set of Hive agent runtimes accepted at boot. An
	// explicit ADJUTANT_EXPECTED_RUNTIME yields exactly that runtime; otherwise
	// "acp" plus the runtimes native to ACPMode (see DefaultExpectedRuntimes).
	ExpectedRuntimes []string
	// ExpectedRuntimeSet reports an explicit ADJUTANT_EXPECTED_RUNTIME. Without
	// one, a Hive profile decides the runtime.
	ExpectedRuntimeSet bool

	// PromptDoneHook is the resolved post-turn hook executable ("" = disabled);
	// see hook.ResolvePromptDoneHook for ADJUTANT_PROMPT_DONE_HOOK precedence.
	PromptDoneHook    string
	PromptDoneArgs    []string
	PromptDoneTimeout time.Duration

	// FlowWorkItemID enables one-shot ephemeral worker mode when non-empty
	// (FLOW_WORK_ITEM_ID, overridden by --work-item).
	FlowWorkItemID string
	FlowInstanceID string
	// FlowTemplate is the Flow template of a worker's item (FLOW_WORKING_STEP,
	// FLOW_HAND_IN_TRANSITION, FLOW_WORKER_OUTPUT).
	FlowTemplate worker.Template
	// FlowTemplateErr says why FlowTemplate is invalid. It stops workers;
	// persistent runners ignore both.
	FlowTemplateErr error
	FlowBin         string
	WorkerTimeout   time.Duration // 0: unlimited
	WorkerTaskWait  time.Duration
	// WorkerAuthRetryWait is how long a worker whose sign-in was refused waits
	// for its credential file to be replaced; 0: it does not wait.
	WorkerAuthRetryWait time.Duration
	// WorkerWrapup is the last turn after WorkerTimeout, to save the work;
	// 0 turns it and the runner's own save off.
	WorkerWrapup time.Duration
	// TurnBudget bounds each turn of a persistent agent (ADJUTANT_TURN_BUDGET,
	// or a Hive profile's settings.turn_budget, which wins); 0: no budget.
	TurnBudget time.Duration
	// TurnWrapup is the last turn after TurnBudget (ADJUTANT_TURN_WRAPUP,
	// default 3m); 0: none.
	TurnWrapup time.Duration
	// envTurnBudget is ADJUTANT_TURN_BUDGET, which a profile without
	// settings.turn_budget restores.
	envTurnBudget time.Duration
	// SleepAfter is how long a persistent agent stays idle before it goes to
	// sleep (ADJUTANT_SLEEP_AFTER, or a Hive profile's settings.sleep_after,
	// which wins); 0: never. See package idle for when it may sleep at all.
	SleepAfter time.Duration
	// envSleepAfter is ADJUTANT_SLEEP_AFTER, which a profile without
	// settings.sleep_after restores.
	envSleepAfter time.Duration
	// StopSaveTimeout limits the runner's save of the work left in the
	// workspace when a worker is stopped (SIGTERM/SIGINT) before its hand-in
	// (ADJUTANT_STOP_SAVE_TIMEOUT, default 45s); 0 turns that save off.
	StopSaveTimeout time.Duration
	// CheckpointReceiptFile is where the result of that save is written as JSON
	// (ADJUTANT_CHECKPOINT_RECEIPT_FILE); empty: nowhere.
	CheckpointReceiptFile string
	WorkerRecord          bool // print a record of the agent's work (default true)
	FlowRetryAttempts     int
	FlowRetryInterval     time.Duration

	// TLS is ADJUTANT_TLS_{CA,CERT,KEY}, the runner-wide CA bundle and mTLS
	// client certificate (used by the webhook emitter).
	TLS TLSConfig
	// Webhook configures the outbound Standard Webhooks (ADJUTANT_WEBHOOK_*).
	Webhook webhook.Config
	// WebhookErr says why ADJUTANT_WEBHOOK_* is invalid; Webhook is then disabled.
	WebhookErr error

	// ClaudeSettingsOverlay is merged into Claude Code's settings.json
	// (ADJUTANT_CLAUDE_SETTINGS_JSON or ADJUTANT_CLAUDE_SETTINGS_JSON_FILE;
	// nil = none).
	ClaudeSettingsOverlay map[string]any
	// ClaudeSettingsOverlayErr says why the overlay is not used.
	ClaudeSettingsOverlayErr error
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

// Default host paths that hold credentials or state. They are variables only so
// the package tests can point them at a temp root and never read the host's
// real sign-in files.
var (
	defaultSecretsDir   = "/run/secrets"
	defaultAuthShareDir = "/run/workfort-auth"
	defaultStateDir     = "/state"
)

// ErrNoKey marks a configuration whose API key file cannot be read or is empty.
var ErrNoKey = errors.New("no API key")

// keyError makes errors.Is find ErrNoKey without changing the message.
type keyError struct{ error }

func (e keyError) Unwrap() error        { return e.error }
func (e keyError) Is(target error) bool { return target == ErrNoKey }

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
		return Config{}, keyError{fmt.Errorf("anthropic api key: %w", err)}
	}
	if strings.HasPrefix(anthropicAPIKey, "sk-ant-oat") {
		return Config{}, errors.New("ANTHROPIC_API_KEY holds a Claude subscription OAuth token (sk-ant-oat...); provide a Console API key or use CLAUDE_CONFIG_DIR /login instead")
	}

	stateDir := envString(getenv, "ADJUTANT_STATE_DIR", defaultStateDir)
	toolsDir := envString(getenv, "ADJUTANT_TOOLS_DIR", "/opt/workfort/tools")
	acpMode := envString(getenv, "ADJUTANT_ACP_MODE", "agy")
	authKeeper := AuthKeeperFromEnv(getenv)
	agentName := envString(getenv, "ADJUTANT_AGENT_NAME", "adjutant-acp")
	geminiDir := envString(getenv, "ADJUTANT_GEMINI_DIR", filepath.Join(stateDir, "gemini"))
	geminiTokenFile := strings.TrimSpace(getenv("ADJUTANT_GEMINI_TOKEN_FILE"))
	claudeConfigDir := envString(getenv, "ADJUTANT_CLAUDE_CONFIG_DIR", filepath.Join(stateDir, "claude"))
	claudeCredentialsFile := strings.TrimSpace(getenv("ADJUTANT_CLAUDE_CREDENTIALS_FILE"))
	copilotTokenFile := strings.TrimSpace(getenv("ADJUTANT_COPILOT_GITHUB_TOKEN_FILE"))
	copilotToken := ""
	if copilotTokenFile == "" { // like ANTHROPIC_API_KEY_FILE, the file wins
		copilotToken = strings.TrimSpace(getenv("COPILOT_GITHUB_TOKEN"))
	}
	grokAuthFile := strings.TrimSpace(getenv("ADJUTANT_GROK_AUTH_FILE"))
	xaiAPIKey := ""
	if acpMode == HarnessGrok && grokAuthFile == "" {
		xaiAPIKey = strings.TrimSpace(getenv("XAI_API_KEY"))
	}

	authKeeperClaudeOut := strings.TrimSpace(getenv("ADJUTANT_AUTH_KEEPER_CLAUDE_OUT"))
	if authKeeperClaudeOut == "" {
		authKeeperClaudeOut = claudeCredentialsFile
	}
	authKeeperClaudeArgs := strings.Fields(strings.TrimSpace(getenv("ADJUTANT_AUTH_KEEPER_CLAUDE_ARGS")))

	rawHandle, handleSet := lookup("ADJUTANT_SHARKFIN_HANDLE")
	cfg := Config{
		explicit: explicitAgent{
			bin:        strings.TrimSpace(getenv("ADJUTANT_ACP_BIN")),
			args:       strings.Fields(getenv("ADJUTANT_ACP_ARGS")),
			sentinel:   strings.TrimSpace(getenv("ADJUTANT_AUTH_SENTINEL")),
			claudeExec: strings.TrimSpace(getenv("CLAUDE_CODE_EXECUTABLE")),
		},
		ACPMode:      acpMode,
		Provider:     agentProvider(getenv("ADJUTANT_PROVIDER"), acpMode),
		ToolsDir:     toolsDir,
		AgentName:    agentName,
		AgentNameSet: strings.TrimSpace(getenv("ADJUTANT_AGENT_NAME")) != "",

		AuthShareDir:         envString(getenv, "ADJUTANT_AUTH_SHARE_DIR", defaultAuthShareDir),
		SecretsDir:           envString(getenv, "ADJUTANT_SECRETS_DIR", defaultSecretsDir),
		ProfileRetryInterval: envDuration(getenv, "ADJUTANT_PROFILE_RETRY_INTERVAL", 5*time.Second),
		NoticeChannel:        strings.TrimSpace(getenv("ADJUTANT_NOTICE_CHANNEL")),

		StateDir:                 stateDir,
		GeminiDir:                geminiDir,
		GeminiTokenFile:          geminiTokenFile,
		ClaudeConfigDir:          claudeConfigDir,
		ClaudeCredentialsFile:    claudeCredentialsFile,
		AnthropicAPIKey:          anthropicAPIKey,
		CopilotConfigDir:         envString(getenv, "ADJUTANT_COPILOT_CONFIG_DIR", filepath.Join(stateDir, "copilot")),
		CopilotGitHubTokenFile:   copilotTokenFile,
		CopilotGitHubToken:       copilotToken,
		CopilotAvailableTools:    strings.TrimSpace(getenv("ADJUTANT_COPILOT_AVAILABLE_TOOLS")),
		CopilotExcludedTools:     strings.TrimSpace(getenv("ADJUTANT_COPILOT_EXCLUDED_TOOLS")),
		GrokConfigDir:            envString(getenv, "ADJUTANT_GROK_CONFIG_DIR", filepath.Join(stateDir, "grok")),
		GrokAuthFile:             grokAuthFile,
		XAIAPIKey:                xaiAPIKey,
		grokExec:                 strings.TrimSpace(getenv("GROK_EXECUTABLE")),
		grokPath:                 findInPath(getenv("PATH"), HarnessGrok),
		AuthPollInterval:         envDuration(getenv, "ADJUTANT_AUTH_POLL_INTERVAL", 5*time.Second),
		AuthKeeper:               authKeeper,
		AuthKeeperInterval:       envDuration(getenv, "ADJUTANT_AUTH_KEEPER_INTERVAL", 15*time.Second),
		AuthKeeperRefreshLead:    envDuration(getenv, "ADJUTANT_AUTH_KEEPER_REFRESH_LEAD", 5*time.Minute),
		AuthKeeperRefreshTimeout: envDuration(getenv, "ADJUTANT_AUTH_KEEPER_REFRESH_TIMEOUT", 2*time.Minute),
		AuthKeeperOutputMode:     envFileMode(getenv, "ADJUTANT_AUTH_KEEPER_OUTPUT_MODE", 0o600),
		AuthKeeperClaudeOut:      authKeeperClaudeOut,
		AuthKeeperShareDir:       strings.TrimSpace(getenv("ADJUTANT_AUTH_KEEPER_SHARE_DIR")),
		AuthKeeperPoll:           envDuration(getenv, "ADJUTANT_AUTH_KEEPER_POLL", 5*time.Second),
		AuthKeeperClaudeArgs:     authKeeperClaudeArgs,
		ModelAccounts:            splitList(getenv("ADJUTANT_ACCOUNT")),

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
		HealthAddr:       strings.TrimSpace(getenv(livez.AddrEnv)),
		SelfTurnQuiet:    envDuration(getenv, "ADJUTANT_SELF_TURN_QUIET", acpclient.DefaultSelfTurnQuiet),
		DrainIdleTimeout: envDuration(getenv, "ADJUTANT_DRAIN_IDLE_TIMEOUT", drain.DefaultIdleTimeout),
		HandoffTimeout:   envDuration(getenv, "ADJUTANT_HANDOFF_TIMEOUT", 2*time.Minute),

		SessionStartTimeout: envPositiveDuration(getenv, "ADJUTANT_SESSION_START_TIMEOUT", DefaultSessionStartTimeout),

		CronMaxSchedules:   envInt(getenv, "ADJUTANT_CRON_MAX_SCHEDULES", 10),
		CronMinInterval:    envPositiveDuration(getenv, "ADJUTANT_CRON_MIN_INTERVAL", 5*time.Minute),
		CronMaxPromptBytes: envInt(getenv, "ADJUTANT_CRON_MAX_PROMPT_BYTES", 8<<10),

		RecentMessagesMax:      envInt(getenv, "ADJUTANT_RECENT_MESSAGES_MAX", 20),
		RecentMessagesMaxBytes: envInt(getenv, "ADJUTANT_RECENT_MESSAGES_MAX_BYTES", 4096),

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
		HiveRetryAttempts:         envInt(getenv, "ADJUTANT_HIVE_RETRY_ATTEMPTS", 10),
		HiveRetryInterval:         envDuration(getenv, "ADJUTANT_HIVE_RETRY_INTERVAL", 2*time.Second),
		HiveMemoryMaxBytes:        envInt(getenv, "ADJUTANT_HIVE_MEMORY_MAX_BYTES", 16384),
		HiveTeamMemoryMaxBytes:    envInt(getenv, "ADJUTANT_HIVE_TEAM_MEMORY_MAX_BYTES", 8192),
		HiveOrgMemoryMaxBytes:     envInt(getenv, "ADJUTANT_HIVE_ORG_MEMORY_MAX_BYTES", 8192),
		HiveProjectMemoryMaxBytes: envInt(getenv, "ADJUTANT_HIVE_PROJECT_MEMORY_MAX_BYTES", 8192),
		ExpectedRuntime:           envString(getenv, "ADJUTANT_EXPECTED_RUNTIME", "acp"),
		ExpectedRuntimes:          expectedRuntimes(getenv("ADJUTANT_EXPECTED_RUNTIME"), acpMode),
		ExpectedRuntimeSet:        strings.TrimSpace(getenv("ADJUTANT_EXPECTED_RUNTIME")) != "",

		PromptDoneHook:    hook.ResolvePromptDoneHook(getenv("ADJUTANT_PROMPT_DONE_HOOK"), getenv("ALLOT_HUB_URL"), toolsDir),
		PromptDoneArgs:    strings.Fields(strings.TrimSpace(getenv("ADJUTANT_PROMPT_DONE_ARGS"))),
		PromptDoneTimeout: envDuration(getenv, "ADJUTANT_PROMPT_DONE_TIMEOUT", hook.DefaultTimeout),

		FlowWorkItemID:        strings.TrimSpace(getenv("FLOW_WORK_ITEM_ID")),
		FlowInstanceID:        strings.TrimSpace(getenv("FLOW_INSTANCE_ID")),
		FlowBin:               envString(getenv, "ADJUTANT_FLOW_BIN", "flow"),
		WorkerTimeout:         workerTimeout(getenv),
		WorkerTaskWait:        envDuration(getenv, "ADJUTANT_WORKER_TASK_WAIT", 10*time.Minute),
		WorkerAuthRetryWait:   max(0, envDuration(getenv, "ADJUTANT_WORKER_AUTH_RETRY_WAIT", 30*time.Second)),
		WorkerWrapup:          max(0, envDuration(getenv, "ADJUTANT_WORKER_WRAPUP", 5*time.Minute)),
		TurnBudget:            max(0, envDuration(getenv, "ADJUTANT_TURN_BUDGET", 0)),
		TurnWrapup:            max(0, envDuration(getenv, "ADJUTANT_TURN_WRAPUP", 3*time.Minute)),
		SleepAfter:            max(0, envDuration(getenv, "ADJUTANT_SLEEP_AFTER", 0)),
		StopSaveTimeout:       max(0, envDuration(getenv, "ADJUTANT_STOP_SAVE_TIMEOUT", 45*time.Second)),
		CheckpointReceiptFile: envString(getenv, "ADJUTANT_CHECKPOINT_RECEIPT_FILE", ""),
		WorkerRecord:          workrecord.Enabled(getenv(workrecord.EnvName)),
		FlowRetryAttempts:     envInt(getenv, "ADJUTANT_FLOW_RETRY_ATTEMPTS", 5),
		FlowRetryInterval:     envDuration(getenv, "ADJUTANT_FLOW_RETRY_INTERVAL", 2*time.Second),
	}
	cfg.envTurnBudget = cfg.TurnBudget
	cfg.envSleepAfter = cfg.SleepAfter
	cfg.TLS = fallbackTLS
	cfg.FlowTemplate, cfg.FlowTemplateErr = worker.LoadTemplate(getenv)
	// Webhooks are fail-open: an invalid setting disables them (the runner
	// logs WebhookErr) instead of stopping the runner.
	cfg.Webhook, cfg.WebhookErr = webhook.LoadConfig(getenv, ReadSecretFile)
	// The settings overlay is fail-open too: an unusable one is logged and
	// skipped.
	cfg.ClaudeSettingsOverlay, cfg.ClaudeSettingsOverlayErr = loadClaudeSettingsOverlay(getenv)
	cfg.resolveAgent()

	return cfg, nil
}

// explicitAgent holds env settings that replace the defaults of one ACP agent.
type explicitAgent struct {
	bin        string
	args       []string
	sentinel   string
	claudeExec string
}

// ClaudeExplicit is CLAUDE_CODE_EXECUTABLE as set, "" if it is not set.
func (c Config) ClaudeExplicit() string { return c.explicit.claudeExec }

// resolveAgent sets the fields that follow from ACPMode and the credentials.
func (c *Config) resolveAgent() {
	claude := isClaudeACPMode(c.ACPMode)
	pinDir := c.resolveClaudeCodeVersion(claude)

	c.ClaudeCodeExecutable = c.explicit.claudeExec
	if c.ClaudeCodeExecutable == "" && pinDir != "" {
		c.ClaudeCodeExecutable = filepath.Join(pinDir, "claude")
	}
	if c.ClaudeCodeExecutable == "" && (claude || c.AuthKeeper) {
		fallback := ""
		if c.AuthKeeper {
			fallback = "claude"
		}
		c.ClaudeCodeExecutable = resolveToolsBinary(c.ToolsDir, "claude", fallback)
	}

	c.ACPBin = c.explicit.bin
	if c.ACPBin == "" {
		name := HarnessAgy
		switch {
		case claude:
			name = HarnessClaude
		case c.ACPMode == HarnessCopilot:
			name = "copilot"
		}
		if c.ACPMode == HarnessGrok {
			c.ACPBin = c.GrokProgram()
		} else {
			c.ACPBin = resolveToolsBinary(c.ToolsDir, name, "/usr/local/bin/"+name)
		}
		if pinDir != "" {
			// The connector staged with this Claude Code version, if any.
			if connector := filepath.Join(pinDir, HarnessClaude); isFile(connector) {
				c.ACPBin = connector
			}
		}
	}

	c.ACPArgs = c.explicit.args
	if len(c.ACPArgs) == 0 {
		switch c.ACPMode {
		case HarnessAgy:
			c.ACPArgs = []string{
				"acp",
				"--stdio",
				"--gemini-dir", c.GeminiDir,
				"--dangerously-skip-permissions",
				"--disable-telemetry",
			}
		case HarnessCopilot:
			c.ACPArgs = c.copilotArgs(c.CopilotAvailableTools, true)
		case HarnessGrok:
			c.ACPArgs = grokArgs()
		}
	}

	c.AuthSentinel = c.explicit.sentinel
	if c.AuthSentinel == "" {
		switch {
		case c.ACPMode == HarnessAgy && c.GeminiTokenFile != "":
			c.AuthSentinel = c.GeminiTokenFile
		case c.ACPMode == HarnessAgy:
			c.AuthSentinel = c.AgyTokenPath()
		case claude && c.AnthropicAPIKey != "":
		case claude && c.ClaudeCredentialsFile != "":
			c.AuthSentinel = c.ClaudeCredentialsFile
		case claude:
			c.AuthSentinel = filepath.Join(c.ClaudeConfigDir, ".credentials.json")
		case c.ACPMode == HarnessCopilot && c.CopilotGitHubToken != "":
		case c.ACPMode == HarnessCopilot && c.CopilotGitHubTokenFile != "":
			c.AuthSentinel = c.CopilotGitHubTokenFile
		case c.ACPMode == HarnessCopilot:
			c.AuthSentinel = filepath.Join(c.CopilotConfigDir, "config.json")
		case c.ACPMode == HarnessGrok && c.XAIAPIKey != "":
		case c.ACPMode == HarnessGrok && c.GrokAuthFile != "":
			c.AuthSentinel = c.GrokAuthFile
		case c.ACPMode == HarnessGrok:
			c.AuthSentinel = c.GrokAuthPath()
		}
	}
}

// ClaudeConnector is the binary and the arguments of claude-agent-acp, as
// ADJUTANT_ACP_MODE=claude would choose them, whatever the mode is. An explicit
// ADJUTANT_ACP_BIN and ADJUTANT_ACP_ARGS are kept only when the mode is Claude.
func (c Config) ClaudeConnector() (bin string, args []string) {
	if isClaudeACPMode(c.ACPMode) {
		return c.ACPBin, c.ACPArgs
	}
	return resolveToolsBinary(c.ToolsDir, HarnessClaude, "/usr/local/bin/"+HarnessClaude), nil
}

// CopilotConnector is the binary and the arguments of the Copilot CLI's ACP
// server, with no tools, whatever the mode is: only the session's list of
// models is read. An explicit ADJUTANT_ACP_BIN is kept only in Copilot mode.
func (c Config) CopilotConnector() (bin string, args []string) {
	bin = resolveToolsBinary(c.ToolsDir, HarnessCopilot, "/usr/local/bin/"+HarnessCopilot)
	if c.ACPMode == HarnessCopilot && c.explicit.bin != "" {
		bin = c.explicit.bin
	}
	return bin, c.copilotArgs("", false)
}

// copilotArgs are the default arguments of the Copilot CLI. Without onlyIfSet,
// --available-tools is passed also when availableTools is "" (no tools).
func (c Config) copilotArgs(availableTools string, onlyIfSet bool) []string {
	args := []string{"--acp", "--stdio"}
	if availableTools != "" || !onlyIfSet {
		args = append(args, "--available-tools", availableTools)
	}
	if c.CopilotExcludedTools != "" {
		args = append(args, "--excluded-tools", c.CopilotExcludedTools)
	}
	return args
}

// CheckACPArgs are the arguments of the agent for a provider test (--check).
// The Copilot CLI gets no tools there, unless ADJUTANT_ACP_ARGS replaces them:
// it may run a tool without asking for the permission that the test refuses.
func (c Config) CheckACPArgs() []string {
	if c.ACPMode == HarnessCopilot && len(c.explicit.args) == 0 {
		return c.copilotArgs("", false)
	}
	return c.ACPArgs
}

// CopilotToken returns the GitHub token for the Copilot CLI, read anew from
// CopilotGitHubTokenFile, or "" if the CLI uses its own sign-in. An unreadable
// or empty token file gives an ErrNoKey error.
func (c Config) CopilotToken() (string, error) {
	if c.copilotRef != "" {
		_, kind, token, err := c.copilotCredential()
		if err != nil {
			return "", keyError{err}
		}
		log.Printf("adjutant-acp: Copilot sign-in from %s", kind)
		return token, nil
	}
	if c.CopilotGitHubTokenFile != "" {
		token, err := readToolSecretFile(c.CopilotGitHubTokenFile)
		if err != nil {
			return "", keyError{fmt.Errorf("copilot github token: %w", err)}
		}
		return token, nil
	}
	return c.CopilotGitHubToken, nil
}

// AgyTokenPath is where agy reads its OAuth token.
func (c Config) AgyTokenPath() string {
	return filepath.Join(c.GeminiDir, "antigravity-cli", "antigravity-oauth-token")
}

// WebhookHTTPClient returns the HTTP client of the webhook emitter. With
// ADJUTANT_TLS_* it verifies sinks with ADJUTANT_TLS_CA and presents the mTLS
// client certificate; otherwise the system roots apply, which include
// ADJUTANT_EXTRA_CA_FILE.
func WebhookHTTPClient(c Config) (*http.Client, error) {
	if !c.TLS.Enabled() {
		return webhook.NewHTTPClient(nil), nil
	}
	tlsCfg, err := BuildTLSConfig(c.TLS)
	if err != nil {
		return nil, fmt.Errorf("webhook TLS: %w", err)
	}
	return webhook.NewHTTPClient(tlsCfg), nil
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

// readToolSecretFile is ReadSecretFile for a sign-in that goes to the agent:
// after the privilege drop it is read as the tool user. A shared sign-in can be
// in a folder that tools can write, where a symlink must not make the runner
// hand out a file of its own.
func readToolSecretFile(path string) (string, error) {
	if !toolfs.Split() {
		return ReadSecretFile(path)
	}
	data, err := toolfs.ReadFile(path)
	if err != nil {
		return "", err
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

// resolveClaudeCodeVersion sets ClaudeCodeVersion and ClaudeCodeVersionNote
// from the profile's pin and returns <ToolsDir>/versions/<ver> when that
// version is installed and used, else "". Only Claude harnesses use a pin.
func (c *Config) resolveClaudeCodeVersion(claude bool) string {
	c.ClaudeCodeVersion, c.ClaudeCodeVersionNote = "", ""
	if !claude {
		return ""
	}
	if c.claudeCodePinNote != "" {
		c.ClaudeCodeVersionNote = c.claudeCodePinNote
		return ""
	}
	pin := c.claudeCodePin
	if pin == "" {
		return ""
	}
	dir := filepath.Join(c.ToolsDir, ClaudeCodeVersionsDir, pin)
	switch {
	case !isFile(filepath.Join(dir, "claude")):
		c.ClaudeCodeVersionNote = fmt.Sprintf("claude_code_version %s is not installed: using the default", pin)
		return ""
	case c.explicit.claudeExec != "":
		c.ClaudeCodeVersionNote = fmt.Sprintf("claude_code_version %s is not used: CLAUDE_CODE_EXECUTABLE is set", pin)
		return ""
	}
	c.ClaudeCodeVersion = pin
	return dir
}

// isFile reports whether path is there and is not a directory.
func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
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
	case mode == HarnessCopilot:
		return []string{"acp", "copilot"}
	case mode == HarnessGrok:
		return []string{"acp", "grok"}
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

// agentProvider returns the canonical name of an explicitly set provider, else
// the provider of the mode's agent. An unknown name gives "": it is published,
// and could be an endpoint.
func agentProvider(explicit, mode string) string {
	switch p := strings.ToLower(strings.TrimSpace(explicit)); p {
	case "anthropic", "google", "openai-compatible", "github-copilot", ProviderGrok:
		return p
	case "openai":
		return "openai-compatible"
	case "grok":
		return ProviderGrok
	case "":
		switch {
		case isClaudeACPMode(mode):
			return "anthropic"
		case mode == HarnessAgy:
			return "google"
		case mode == HarnessCopilot:
			return "github-copilot"
		case mode == HarnessGrok:
			return ProviderGrok
		}
	}
	return ""
}

// Harness is the Hive name of the ACP agent.
func (c Config) Harness() string {
	if isClaudeACPMode(c.ACPMode) {
		return HarnessClaude
	}
	return c.ACPMode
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

func envPositiveDuration(getenv func(string) string, key string, def time.Duration) time.Duration {
	if d := envDuration(getenv, key, def); d > 0 {
		return d
	}
	return def
}

// DefaultSessionStartTimeout bounds each step of an agent session start when
// ADJUTANT_SESSION_START_TIMEOUT is unset, unparsable or not positive. A cold
// claude-agent-acp on a slow VM can take well over 30 s for session/new.
const DefaultSessionStartTimeout = 90 * time.Second

// DefaultWorkerTimeout bounds a one-shot worker when ADJUTANT_WORKER_TIMEOUT
// is unset, unparsable or negative.
const DefaultWorkerTimeout = 2 * time.Hour

// workerTimeout reads ADJUTANT_WORKER_TIMEOUT. 0, "unlimited" and "none" (in
// any case) mean unlimited, returned as 0. A negative value, or one that is not
// a duration, falls back to DefaultWorkerTimeout with a warning.
func workerTimeout(getenv func(string) string) time.Duration {
	v := strings.TrimSpace(getenv("ADJUTANT_WORKER_TIMEOUT"))
	switch strings.ToLower(v) {
	case "":
		return DefaultWorkerTimeout
	case "unlimited", "none":
		return 0
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		log.Printf("adjutant-acp: warning: ADJUTANT_WORKER_TIMEOUT=%q is not a duration; using the default %s", v, DefaultWorkerTimeout)
		return DefaultWorkerTimeout
	}
	if d < 0 {
		log.Printf("adjutant-acp: warning: ADJUTANT_WORKER_TIMEOUT=%s is negative; using the default %s", d, DefaultWorkerTimeout)
		return DefaultWorkerTimeout
	}
	return d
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

// AuthKeeperFromEnv reports whether ADJUTANT_AUTH_KEEPER asks for keeper mode.
func AuthKeeperFromEnv(getenv func(string) string) bool {
	return envBool(getenv, "ADJUTANT_AUTH_KEEPER")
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

// splitList splits a comma-separated list, without empty entries.
func splitList(v string) []string {
	var out []string
	for _, f := range strings.Split(v, ",") {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}
