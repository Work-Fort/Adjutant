// SPDX-License-Identifier: Apache-2.0

package config

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/catalog"
	"github.com/Work-Fort/Adjutant/native/internal/clientcert"
	"github.com/Work-Fort/Adjutant/native/internal/drain"
	"github.com/Work-Fort/Adjutant/native/internal/hook"
	"github.com/Work-Fort/Adjutant/native/internal/network"
	"github.com/Work-Fort/Adjutant/native/internal/webhook"
	"github.com/Work-Fort/Adjutant/native/internal/worker"
	"github.com/Work-Fort/Adjutant/native/internal/workrecord"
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
// When CAFile is set, only its certificates are trusted (no system roots): use
// this for private services such as Hive. For LLM provider endpoints use
// ProviderTransport.
func BuildTLSConfig(t TLSConfig) (*tls.Config, error) {
	return buildTLSConfig(t, x509.NewCertPool())
}

// BuildLLMTLSConfig is BuildTLSConfig for LLM provider endpoints: CAFile
// certificates are trusted in addition to the system roots, so a private CA
// does not break verification of public endpoints. It allows TLS 1.2, because
// company proxies that inspect traffic may not speak 1.3.
func BuildLLMTLSConfig(t TLSConfig) (*tls.Config, error) {
	pool, err := x509.SystemCertPool()
	if err != nil {
		pool = x509.NewCertPool()
	}
	tlsCfg, err := buildTLSConfig(t, pool)
	if err != nil {
		return nil, err
	}
	tlsCfg.MinVersion = tls.VersionTLS12
	return tlsCfg, nil
}

// ProviderTransport returns the transport for an LLM provider endpoint. It uses
// the proxy variables.
func ProviderTransport(t TLSConfig) (http.RoundTripper, error) {
	tlsCfg, err := BuildLLMTLSConfig(t)
	if err != nil {
		return nil, err
	}
	return network.ProviderTransport(tlsCfg), nil
}

// buildTLSConfig adds the CAFile certificates to pool and trusts the result.
// Without a CAFile, RootCAs stays nil (Go's default system roots).
func buildTLSConfig(t TLSConfig, pool *x509.CertPool) (*tls.Config, error) {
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
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, fmt.Errorf("parse CA bundle %s: no certificates found", t.CAFile)
		}
		tlsCfg.RootCAs = pool
	}

	return tlsCfg, nil
}

// Provider identifiers accepted by ADJUTANT_PROVIDER. They match the Sharkfin
// agent metadata `provider` contract (anthropic | google | openai-compatible |
// github-copilot), to which xai is an addition.
const (
	ProviderOpenAICompatible = "openai-compatible"
	ProviderGoogle           = "google"
	ProviderAnthropic        = "anthropic"
	ProviderGitHubCopilot    = "github-copilot"
	// ProviderOpenAIChatGPT serves a ChatGPT plan through the token sharing
	// interface (https://developers.openai.com/siwc/token-sharing-open-source):
	// only the official endpoint, only the responses-loop harness, and only
	// a ChatGPT access token, never an API key.
	ProviderOpenAIChatGPT = "openai-chatgpt"
	// ProviderXAI serves Grok models with a pay-as-you-go xAI API key. It
	// pins XAIBaseURL, so that the key never goes to another host.
	ProviderXAI = "xai"
)

// OpenAIChatGPTBaseURL is the only base URL of ADJUTANT_PROVIDER=openai-chatgpt:
// the plan's access token is never sent anywhere else.
const OpenAIChatGPTBaseURL = "https://api.openai.com/v1"

// GoogleOpenAIBaseURL is the default base URL for ADJUTANT_PROVIDER=google.
const GoogleOpenAIBaseURL = "https://generativelanguage.googleapis.com/v1beta/openai"

// XAIBaseURL is the only base URL of ADJUTANT_PROVIDER=xai: any other one is
// refused. Gateways use openai-compatible.
const XAIBaseURL = "https://api.x.ai/v1"

// ErrInvalidProvider marks an unknown or not-yet-supported ADJUTANT_PROVIDER;
// the runner exits 2 (configuration error, do not restart-loop).
var ErrInvalidProvider = errors.New("invalid ADJUTANT_PROVIDER")

// ErrNoKey marks a configuration whose API key is missing: no key is set for a
// provider that needs one, or its file cannot be read or is empty.
var ErrNoKey = errors.New("no API key")

// keyError makes errors.Is find ErrNoKey without changing the message.
type keyError struct{ error }

func (e keyError) Unwrap() error        { return e.error }
func (e keyError) Is(target error) bool { return target == ErrNoKey }

// AnthropicBaseURL is the default base URL for ADJUTANT_PROVIDER=anthropic.
const AnthropicBaseURL = "https://api.anthropic.com"

// Harness identifiers (Hive profile `harness`): the wire protocol of the
// agent loop. openai-loop speaks Chat Completions (openai-compatible, google, xai);
// responses-loop speaks the OpenAI Responses API (openai-compatible,
// openai-chatgpt, xai);
// anthropic-loop speaks the Anthropic Messages API.
const (
	HarnessOpenAILoop    = "openai-loop"
	HarnessResponsesLoop = "responses-loop"
	HarnessAnthropicLoop = "anthropic-loop"
)

// RuntimeName is the canonical Hive profile `runtime` served by this binary.
const RuntimeName = "adjutant-native"

// RuntimeAliases are the runtime tokens this binary also serves during the
// adjutant-openai -> adjutant-native transition: the canonical name, its
// short form, and the former names. All of them normalize to RuntimeName.
var RuntimeAliases = []string{RuntimeName, "native", "adjutant-openai", "openai"}

// IsRuntimeAlias reports whether runtime names this binary (see RuntimeAliases).
func IsRuntimeAlias(runtime string) bool {
	return slices.Contains(RuntimeAliases, strings.ToLower(strings.TrimSpace(runtime)))
}

// ParseProvider normalizes ADJUTANT_PROVIDER. Empty, "openai-compatible" and
// the alias "openai" yield openai-compatible; "openai-chatgpt", "google",
// "anthropic" and "xai" yield themselves. "github-copilot" is reserved (Copilot runs as an ACP mode).
func ParseProvider(raw string) (string, error) {
	switch v := strings.ToLower(strings.TrimSpace(raw)); v {
	case "", ProviderOpenAICompatible, "openai":
		return ProviderOpenAICompatible, nil
	case ProviderGoogle:
		return ProviderGoogle, nil
	case ProviderAnthropic:
		return ProviderAnthropic, nil
	case ProviderOpenAIChatGPT:
		return ProviderOpenAIChatGPT, nil
	case ProviderXAI:
		return ProviderXAI, nil
	case ProviderGitHubCopilot:
		return "", fmt.Errorf("%w: %q is reserved and is not supported by adjutant-native (use openai-compatible, openai-chatgpt, google, anthropic or xai)", ErrInvalidProvider, v)
	default:
		return "", fmt.Errorf("%w: unknown provider %q (valid: openai-compatible, openai, openai-chatgpt, google, anthropic, xai)", ErrInvalidProvider, raw)
	}
}

// ParseHarness normalizes a harness name. Empty stays empty: Finalize then
// selects the default for the provider and its endpoint.
func ParseHarness(raw, provider string) (string, error) {
	switch v := strings.ToLower(strings.TrimSpace(raw)); v {
	case "":
		return v, nil
	case HarnessOpenAILoop:
		if provider == ProviderOpenAIChatGPT {
			return "", fmt.Errorf("%w: provider %s requires harness %s, got %q", ErrInvalidProvider, provider, HarnessResponsesLoop, v)
		}
		return v, nil
	case HarnessResponsesLoop:
		if provider != ProviderOpenAICompatible && provider != ProviderOpenAIChatGPT && provider != ProviderXAI {
			return "", fmt.Errorf("%w: harness %q requires provider openai-compatible, openai-chatgpt or xai, got %q", ErrInvalidProvider, v, provider)
		}
		return v, nil
	case HarnessAnthropicLoop:
		if provider != ProviderAnthropic {
			return "", fmt.Errorf("%w: harness %q requires provider anthropic, got %q", ErrInvalidProvider, v, provider)
		}
		return v, nil
	default:
		return "", fmt.Errorf("%w: unknown harness %q (valid: openai-loop, responses-loop, anthropic-loop)", ErrInvalidProvider, raw)
	}
}

// defaultHarness is the harness when none is configured. Azure OpenAI keeps
// openai-loop: it serves the Responses API only in some regions and through its
// v1 endpoint (https://learn.microsoft.com/azure/foundry/openai/how-to/responses).
func defaultHarness(provider, baseURL string) string {
	if provider == ProviderAnthropic {
		return HarnessAnthropicLoop
	}
	if provider == ProviderOpenAIChatGPT || provider == ProviderXAI {
		return HarnessResponsesLoop
	}
	if provider == ProviderOpenAICompatible && isOpenAI(baseURL) {
		return HarnessResponsesLoop
	}
	return HarnessOpenAILoop
}

// Config holds all runtime configuration for adjutant-native.
//
// The OpenAI* endpoint fields hold the resolved inference endpoint for every
// harness (for anthropic they are filled from ADJUTANT_ANTHROPIC_*).
type Config struct {
	// Provider is the canonical ADJUTANT_PROVIDER value (openai-compatible,
	// openai-chatgpt, google, anthropic or xai).
	Provider string
	// Harness is the loop wire protocol (openai-loop, responses-loop or
	// anthropic-loop). Before Finalize, "" means that none is configured.
	Harness string
	// PlanUsage (ADJUTANT_OPENAI_PLAN_USAGE) says that the credential uses a
	// ChatGPT plan, for which OpenAI accepts fewer request fields. Provider
	// openai-chatgpt switches it on by itself.
	PlanUsage     bool
	OpenAIBaseURL string
	OpenAIModel   string
	OpenAIAPIKey  string
	// OpenAIAPIKeyFile is the file OpenAIAPIKey was read from, "" for a key
	// given in an environment variable. The openai-loop and responses-loop
	// clients read it again before every request, so a key replaced on disk
	// (such as the access token the ChatGPT keeper publishes) is used without
	// a restart.
	OpenAIAPIKeyFile string
	OpenAITLS        TLSConfig

	// Account is the Hive provider account name (profile `account`,
	// ADJUTANT_ACCOUNT); used only by `adjutant-native models --push`.
	Account string
	// AllotAccount and AllotProvider are the profile's Allot slugs
	// (allot_account, allot_provider), exported to the prompt_done hook as
	// ALLOT_ACCOUNT / ALLOT_PROVIDER; "" if unset.
	AllotAccount  string
	AllotProvider string
	// CredentialRef names the API key file under SecretsDir, or for provider
	// openai-chatgpt the folder under AuthShareDir holding access-token
	// (ADJUTANT_CREDENTIAL_REF or Hive profile `credential_ref`).
	CredentialRef string
	// Dispatched reports that the profile of this worker comes from
	// ADJUTANT_DISPATCH_PROFILE_JSON: the runtime of its Hive agent record then
	// does not matter, and Hive's profile is never applied.
	Dispatched bool

	SecretsDir string
	// AuthShareDir holds one credential folder per Hive credential_ref
	// (ADJUTANT_AUTH_SHARE_DIR); provider openai-chatgpt reads its
	// credential_ref from <AuthShareDir>/<ref>/access-token, and
	// `adjutant drain --status --json` reports the entry names.
	AuthShareDir string
	// ExtraBody is merged into every inference request body (settings.extra_body,
	// ADJUTANT_EXTRA_BODY); it can never override model, messages or tools.
	ExtraBody   map[string]json.RawMessage
	Temperature *float64
	TopP        *float64
	// MaxOutputTokens is Hive settings.max_output_tokens or
	// ADJUTANT_MAX_OUTPUT_TOKENS (0 = unset); a vsock:// run requires it. The loop
	// lowers it per request so prompt and output fit ContextWindow together.
	MaxOutputTokens int
	// LocalMode (ADJUTANT_LOCAL_MODE) enables the loopback base-URL rewrite to
	// the container host gateway (host.docker.internal / host.containers.internal).
	LocalMode string
	// ProfileRevision is the Hive profile_revision applied at startup (0 = none).
	ProfileRevision int64

	// Anthropic Messages API knobs (harness anthropic-loop).
	AnthropicAuthScheme  string // x-api-key | bearer
	AnthropicMaxTokens   int
	AnthropicEffort      string
	AnthropicThinking    string // adaptive | enabled | off
	AnthropicPromptCache bool
	// AnthropicServerCompaction lets anthropic-loop ask the Messages API to
	// compact the history (compact_20260112) instead of summarizing it with
	// its own request (ADJUTANT_ANTHROPIC_SERVER_COMPACTION, default off).
	AnthropicServerCompaction bool
	// EchoReasoningContent sends assistant reasoning_content back in request
	// history (ADJUTANT_OPENAI_ECHO_REASONING_CONTENT, default false). Kimi K2
	// thinking models need it on tool-call turns; some endpoints reject it.
	EchoReasoningContent bool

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
	// ExpectedRuntime is the explicit ADJUTANT_EXPECTED_RUNTIME, or "native"
	// when it is unset.
	ExpectedRuntime string
	// ExpectedRuntimes are the Hive agent runtimes this binary accepts: an
	// explicit ADJUTANT_EXPECTED_RUNTIME yields exactly that runtime;
	// otherwise all of RuntimeAliases.
	ExpectedRuntimes []string
	// ExpectedRuntimeSet reports an explicit ADJUTANT_EXPECTED_RUNTIME. Without
	// one, a Hive profile decides the runtime.
	ExpectedRuntimeSet bool
	// ProfileRetryInterval is the first delay between attempts to apply a
	// profile that cannot be used.
	ProfileRetryInterval time.Duration
	// NoticeChannel is the Sharkfin channel for such failures ("" = derived
	// from the agent's identity, "none" = no notices).
	NoticeChannel string

	SharkfinBin       string
	SharkfinHandle    string
	SharkfinHandleSet bool
	WatchBurst        time.Duration
	PreemptGrace      time.Duration

	// DrainSocket is the `adjutant drain` control socket; DrainIdleTimeout ends
	// a drain that was not followed by a stop (<= 0 disables).
	DrainSocket      string
	DrainIdleTimeout time.Duration
	// HandoffTimeout bounds the turn that saves a handoff note during a drain
	// (<= 0 disables the turn).
	HandoffTimeout time.Duration
	// RecentMessagesMax and RecentMessagesMaxBytes limit the list of recent
	// Sharkfin messages in the first turn (<= 0 disables it).
	RecentMessagesMax      int
	RecentMessagesMaxBytes int
	AgentName              string
	// AgentNameSet reports an explicit ADJUTANT_AGENT_NAME; Hive's agent
	// display name then never replaces it in the prompt_done hook.
	AgentNameSet bool

	StateDir         string
	Workspace        string
	BootstrapFile    string
	BootstrapFileSet bool

	GitRepo       string
	GitBranch     string
	GitSSHKeyFile string
	GitTokenFile  string

	ContextWindow    int
	ContextWindowSet bool // Explicit env or profile setting, not the runner fallback.
	CompactThreshold float64
	// ReasoningBudgetTokens is ADJUTANT_REASONING_BUDGET_TOKENS. When that is
	// unset, Finalize picks the default for MaxOutputTokens. The loop never
	// sends a budget that is not below the output limit of the request.
	ReasoningBudgetTokens int
	// reasoningBudgetDefault: ADJUTANT_REASONING_BUDGET_TOKENS holds no number.
	reasoningBudgetDefault       bool
	CompactReasoningBudgetTokens int
	// ReasoningEffort and CompactReasoningEffort are sent as given for normal
	// turns and compaction, in place of the numeric budget ("" = not set). The
	// Anthropic harness uses AnthropicEffort instead.
	ReasoningEffort        string
	CompactReasoningEffort string
	// LLMMaxRetries bounds retries of 429/503/RESOURCE_EXHAUSTED responses.
	LLMMaxRetries int
	// LLMRetryMaxDelay caps each retry wait (and the honoured Retry-After).
	LLMRetryMaxDelay   time.Duration
	CompactMaxBytes    int
	MaxTurns           int // 0: unlimited
	BashTimeout        time.Duration
	BashMaxOutputBytes int

	// Background jobs (`adjutant bg`): concurrent jobs (<= 0 disables them),
	// default and highest allowed timeout, and log size per job.
	BgMaxJobs     int
	BgTimeout     time.Duration
	BgMaxTimeout  time.Duration
	BgLogMaxBytes int

	// FlowInstanceID overrides the instance of the work item (FLOW_INSTANCE_ID).
	FlowInstanceID string
	// FlowTemplate is the Flow template of a worker's item (FLOW_WORKING_STEP,
	// FLOW_HAND_IN_TRANSITION, FLOW_WORKER_OUTPUT).
	FlowTemplate worker.Template
	// FlowTemplateErr says why FlowTemplate is invalid. It stops workers;
	// persistent runners ignore both.
	FlowTemplateErr error
	// Flow CLI used to read the work item of a one-shot worker, and the time
	// limit for all turns of that worker together.
	FlowBin           string
	FlowRetryAttempts int
	FlowRetryInterval time.Duration

	// TLS is ADJUTANT_TLS_{CA,CERT,KEY}, the runner-wide CA bundle and mTLS
	// client certificate (used by the webhook emitter).
	TLS TLSConfig
	// Webhook configures the outbound Standard Webhooks (ADJUTANT_WEBHOOK_*).
	Webhook webhook.Config
	// WebhookErr says why ADJUTANT_WEBHOOK_* is invalid; Webhook is then disabled.
	WebhookErr     error
	WorkerTimeout  time.Duration // 0: unlimited
	WorkerTaskWait time.Duration // for background jobs after a turn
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

	// Schedules (`adjutant cron`): how many may exist (<= 0 disables them),
	// shortest time between two firings of one, and prompt size.
	CronMaxSchedules   int
	CronMinInterval    time.Duration
	CronMaxPromptBytes int

	// ToolsDir is the shared tools volume (ADJUTANT_TOOLS_DIR).
	ToolsDir string
	// PromptDoneHook is the resolved post-turn hook executable ("" = disabled);
	// see hook.ResolvePromptDoneHook for ADJUTANT_PROMPT_DONE_HOOK precedence.
	PromptDoneHook    string
	PromptDoneArgs    []string
	PromptDoneTimeout time.Duration
}

// Default host paths that hold credentials or state. They are variables only so
// the package tests can point them at a temp root and never read the host's
// real sign-in files.
var (
	defaultSecretsDir   = "/run/secrets"
	defaultAuthShareDir = "/run/workfort-auth"
	defaultStateDir     = "/state"
)

// Load reads and validates Config from the process environment.
func Load() (Config, error) {
	return LoadFromLookup(os.LookupEnv)
}

// LoadUnresolved reads Config from the process environment without the final
// endpoint/key/model checks, so a Hive profile can still fill them in; call
// ApplyProfile (optional) and then Finalize.
func LoadUnresolved() (Config, error) {
	return parse(os.LookupEnv)
}

// LoadUnresolvedFrom is LoadUnresolved with the supplied lookup function.
func LoadUnresolvedFrom(lookup func(string) (string, bool)) (Config, error) {
	return parse(lookup)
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
	cfg, err := parse(lookup)
	if err != nil {
		return Config{}, err
	}
	if err := cfg.Finalize(); err != nil {
		return Config{}, err
	}
	if cfg.HiveURL == "" && cfg.OpenAIModel == "" {
		return Config{}, errors.New("ADJUTANT_NATIVE_MODEL (or ADJUTANT_OPENAI_MODEL) is required when HIVE_URL is unset")
	}
	return cfg, nil
}

func parse(lookup func(string) (string, bool)) (Config, error) {
	getenv := func(k string) string {
		v, _ := lookup(k)
		return v
	}
	window, windowErr := strconv.Atoi(strings.TrimSpace(getenv("ADJUTANT_CONTEXT_WINDOW")))
	if windowErr != nil {
		window = 102400
	}
	fallbackTLS := TLSConfig{
		CertFile: strings.TrimSpace(getenv("ADJUTANT_TLS_CERT")),
		KeyFile:  strings.TrimSpace(getenv("ADJUTANT_TLS_KEY")),
		CAFile:   strings.TrimSpace(getenv("ADJUTANT_TLS_CA")),
	}

	provider, err := ParseProvider(getenv("ADJUTANT_PROVIDER"))
	if err != nil {
		return Config{}, err
	}

	harness, err := ParseHarness(getenv("ADJUTANT_HARNESS"), provider)
	if err != nil {
		return Config{}, err
	}

	var openAIKey, openAIKeyFile string
	switch provider {
	case ProviderGoogle:
		openAIKey, openAIKeyFile, err = resolveGoogleKey(getenv)
		if err != nil {
			return Config{}, err
		}
	case ProviderOpenAIChatGPT:
		openAIKey, openAIKeyFile, err = resolveChatGPTKey(getenv)
		if err != nil {
			return Config{}, err
		}
	case ProviderXAI:
		openAIKey, openAIKeyFile, err = resolveXAIKey(getenv)
		if err != nil {
			return Config{}, err
		}
	default:
		openAIKeyFile = strings.TrimSpace(NativeEnv(getenv, provider, "API_KEY_FILE"))
		openAIKey, err = resolveSecret(openAIKeyFile, NativeEnv(getenv, provider, "API_KEY"))
		if err != nil {
			return Config{}, keyError{fmt.Errorf("%s api key: %w", keyLabel(provider), err)}
		}
	}

	baseURL := NativeEnv(getenv, provider, "BASE_URL")
	model := NativeEnv(getenv, provider, "MODEL")
	endpointTLS := TLSConfig{
		CertFile: strings.TrimSpace(NativeEnv(getenv, provider, "TLS_CERT")),
		KeyFile:  strings.TrimSpace(NativeEnv(getenv, provider, "TLS_KEY")),
		CAFile:   strings.TrimSpace(NativeEnv(getenv, provider, "TLS_CA")),
	}

	extraBody, err := parseExtraBody(getenv("ADJUTANT_EXTRA_BODY"))
	if err != nil {
		return Config{}, fmt.Errorf("ADJUTANT_EXTRA_BODY: %w", err)
	}
	var maxOutputTokens int
	if v := strings.TrimSpace(getenv("ADJUTANT_MAX_OUTPUT_TOKENS")); v != "" {
		if maxOutputTokens, err = strconv.Atoi(v); err != nil || maxOutputTokens <= 0 {
			return Config{}, errors.New("ADJUTANT_MAX_OUTPUT_TOKENS must be a positive integer")
		}
	}
	promptCache, err := envBool(getenv, "ADJUTANT_ANTHROPIC_PROMPT_CACHE", true)
	if err != nil {
		return Config{}, err
	}
	serverCompaction, err := envBool(getenv, "ADJUTANT_ANTHROPIC_SERVER_COMPACTION", false)
	if err != nil {
		return Config{}, err
	}
	authScheme := strings.ToLower(envString(getenv, "ADJUTANT_ANTHROPIC_AUTH_SCHEME", "x-api-key"))
	if authScheme != "x-api-key" && authScheme != "bearer" {
		return Config{}, fmt.Errorf("ADJUTANT_ANTHROPIC_AUTH_SCHEME must be x-api-key or bearer, got %q", authScheme)
	}
	thinking := strings.ToLower(envString(getenv, "ADJUTANT_ANTHROPIC_THINKING", "adaptive"))
	if thinking != "adaptive" && thinking != "enabled" && thinking != "off" {
		return Config{}, fmt.Errorf("ADJUTANT_ANTHROPIC_THINKING must be adaptive, enabled or off, got %q", thinking)
	}
	effort := strings.ToLower(strings.TrimSpace(getenv("ADJUTANT_ANTHROPIC_EFFORT")))
	switch effort {
	case "", "low", "medium", "high", "xhigh", "max":
	default:
		return Config{}, fmt.Errorf("ADJUTANT_ANTHROPIC_EFFORT must be one of low, medium, high, xhigh, max, got %q", effort)
	}
	localMode := strings.ToLower(strings.TrimSpace(getenv("ADJUTANT_LOCAL_MODE")))
	if b, perr := strconv.ParseBool(localMode); perr == nil && !b {
		localMode = ""
	}

	hiveToken, err := resolveSecret(getenv("HIVE_TOKEN_FILE"), getenv("HIVE_TOKEN"))
	if err != nil {
		return Config{}, fmt.Errorf("hive token: %w", err)
	}

	echoReasoning, err := envBool(getenv, "ADJUTANT_OPENAI_ECHO_REASONING_CONTENT", false)
	if err != nil {
		return Config{}, err
	}
	if provider == ProviderOpenAIChatGPT {
		if extraBody != nil {
			return Config{}, fmt.Errorf("%w: ADJUTANT_PROVIDER=%s refuses ADJUTANT_EXTRA_BODY", ErrInvalidProvider, provider)
		}
		if echoReasoning {
			return Config{}, fmt.Errorf("%w: ADJUTANT_PROVIDER=%s refuses ADJUTANT_OPENAI_ECHO_REASONING_CONTENT", ErrInvalidProvider, provider)
		}
	}

	planUsage, err := envBool(getenv, "ADJUTANT_OPENAI_PLAN_USAGE", false)
	if err != nil {
		return Config{}, err
	}

	reasoningEffort, err := ParseReasoningEffort(getenv("ADJUTANT_REASONING_EFFORT"))
	if err != nil {
		return Config{}, fmt.Errorf("ADJUTANT_REASONING_EFFORT %w", err)
	}
	compactReasoningEffort, err := ParseReasoningEffort(getenv("ADJUTANT_COMPACT_REASONING_EFFORT"))
	if err != nil {
		return Config{}, fmt.Errorf("ADJUTANT_COMPACT_REASONING_EFFORT %w", err)
	}

	toolsDir := envString(getenv, "ADJUTANT_TOOLS_DIR", "/opt/workfort/tools")
	rawHandle, handleSet := lookup("ADJUTANT_SHARKFIN_HANDLE")
	cfg := Config{
		Provider:             provider,
		Harness:              harness,
		PlanUsage:            planUsage,
		OpenAIBaseURL:        strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		OpenAIModel:          strings.TrimSpace(model),
		OpenAIAPIKey:         openAIKey,
		OpenAIAPIKeyFile:     openAIKeyFile,
		OpenAITLS:            mergeTLS(endpointTLS, fallbackTLS),
		EchoReasoningContent: echoReasoning,

		Account:                   strings.TrimSpace(getenv("ADJUTANT_ACCOUNT")),
		SecretsDir:                envString(getenv, "ADJUTANT_SECRETS_DIR", defaultSecretsDir),
		AuthShareDir:              envString(getenv, "ADJUTANT_AUTH_SHARE_DIR", defaultAuthShareDir),
		ExtraBody:                 extraBody,
		MaxOutputTokens:           maxOutputTokens,
		LocalMode:                 localMode,
		AnthropicAuthScheme:       authScheme,
		AnthropicMaxTokens:        envInt(getenv, "ADJUTANT_ANTHROPIC_MAX_TOKENS", 64000),
		AnthropicEffort:           effort,
		AnthropicThinking:         thinking,
		AnthropicPromptCache:      promptCache,
		AnthropicServerCompaction: serverCompaction,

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
		ExpectedRuntime:           envString(getenv, "ADJUTANT_EXPECTED_RUNTIME", "native"),
		ExpectedRuntimes:          expectedRuntimes(getenv("ADJUTANT_EXPECTED_RUNTIME")),
		ExpectedRuntimeSet:        strings.TrimSpace(getenv("ADJUTANT_EXPECTED_RUNTIME")) != "",
		ProfileRetryInterval:      envDuration(getenv, "ADJUTANT_PROFILE_RETRY_INTERVAL", 5*time.Second),
		NoticeChannel:             strings.TrimSpace(getenv("ADJUTANT_NOTICE_CHANNEL")),

		SharkfinBin:       envString(getenv, "ADJUTANT_SHARKFIN_BIN", "sharkfin"),
		SharkfinHandle:    strings.TrimSpace(rawHandle),
		SharkfinHandleSet: handleSet,
		WatchBurst:        envDuration(getenv, "ADJUTANT_WATCH_BURST", 3*time.Second),
		PreemptGrace:      envDuration(getenv, "ADJUTANT_PREEMPT_GRACE", 15*time.Second),

		DrainSocket:            drain.SocketPath(getenv),
		DrainIdleTimeout:       envDuration(getenv, "ADJUTANT_DRAIN_IDLE_TIMEOUT", drain.DefaultIdleTimeout),
		HandoffTimeout:         envDuration(getenv, "ADJUTANT_HANDOFF_TIMEOUT", 2*time.Minute),
		RecentMessagesMax:      envInt(getenv, "ADJUTANT_RECENT_MESSAGES_MAX", 20),
		RecentMessagesMaxBytes: envInt(getenv, "ADJUTANT_RECENT_MESSAGES_MAX_BYTES", 4096),
		AgentName:              envString(getenv, "ADJUTANT_AGENT_NAME", RuntimeName),
		AgentNameSet:           strings.TrimSpace(getenv("ADJUTANT_AGENT_NAME")) != "",

		StateDir:         StateDirFromEnv(getenv),
		Workspace:        envString(getenv, "ADJUTANT_WORKSPACE", "/workspace"),
		BootstrapFile:    envString(getenv, "ADJUTANT_BOOTSTRAP_FILE", "/etc/adjutant/bootstrap.md"),
		BootstrapFileSet: strings.TrimSpace(getenv("ADJUTANT_BOOTSTRAP_FILE")) != "",

		GitRepo:       strings.TrimSpace(getenv("ADJUTANT_GIT_REPO")),
		GitBranch:     strings.TrimSpace(getenv("ADJUTANT_GIT_BRANCH")),
		GitSSHKeyFile: strings.TrimSpace(getenv("ADJUTANT_GIT_SSH_KEY_FILE")),
		GitTokenFile:  strings.TrimSpace(getenv("ADJUTANT_GIT_TOKEN_FILE")),

		ContextWindow:                window,
		ContextWindowSet:             windowErr == nil,
		CompactThreshold:             envFloat(getenv, "ADJUTANT_COMPACT_THRESHOLD", 0.75),
		ReasoningBudgetTokens:        envInt(getenv, "ADJUTANT_REASONING_BUDGET_TOKENS", defaultReasoningBudgetTokens),
		reasoningBudgetDefault:       !envIsInt(getenv, "ADJUTANT_REASONING_BUDGET_TOKENS"),
		CompactReasoningBudgetTokens: envInt(getenv, "ADJUTANT_COMPACT_REASONING_BUDGET_TOKENS", 512),
		ReasoningEffort:              reasoningEffort,
		CompactReasoningEffort:       compactReasoningEffort,
		LLMMaxRetries:                envInt(getenv, "ADJUTANT_LLM_MAX_RETRIES", 4),
		LLMRetryMaxDelay:             envDuration(getenv, "ADJUTANT_LLM_RETRY_MAX_DELAY", 60*time.Second),
		CompactMaxBytes:              envInt(getenv, "ADJUTANT_COMPACT_MAX_BYTES", 8192),
		MaxTurns:                     envInt(getenv, "ADJUTANT_MAX_TURNS", 50),
		BashTimeout:                  envDuration(getenv, "ADJUTANT_BASH_TIMEOUT", 120*time.Second),
		BashMaxOutputBytes:           envInt(getenv, "ADJUTANT_BASH_MAX_OUTPUT_BYTES", 32768),

		BgMaxJobs:     envInt(getenv, "ADJUTANT_BG_MAX_JOBS", 4),
		BgTimeout:     envPositiveDuration(getenv, "ADJUTANT_BG_TIMEOUT", 30*time.Minute),
		BgMaxTimeout:  envPositiveDuration(getenv, "ADJUTANT_BG_MAX_TIMEOUT", 2*time.Hour),
		BgLogMaxBytes: envInt(getenv, "ADJUTANT_BG_LOG_MAX_BYTES", 10<<20),

		FlowInstanceID:        strings.TrimSpace(getenv("FLOW_INSTANCE_ID")),
		FlowBin:               envString(getenv, "ADJUTANT_FLOW_BIN", "flow"),
		FlowRetryAttempts:     envInt(getenv, "ADJUTANT_FLOW_RETRY_ATTEMPTS", 5),
		FlowRetryInterval:     envDuration(getenv, "ADJUTANT_FLOW_RETRY_INTERVAL", 2*time.Second),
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

		CronMaxSchedules:   envInt(getenv, "ADJUTANT_CRON_MAX_SCHEDULES", 10),
		CronMinInterval:    envPositiveDuration(getenv, "ADJUTANT_CRON_MIN_INTERVAL", 5*time.Minute),
		CronMaxPromptBytes: envInt(getenv, "ADJUTANT_CRON_MAX_PROMPT_BYTES", 8<<10),

		ToolsDir:          toolsDir,
		PromptDoneHook:    hook.ResolvePromptDoneHook(getenv("ADJUTANT_PROMPT_DONE_HOOK"), getenv("ALLOT_HUB_URL"), toolsDir),
		PromptDoneArgs:    strings.Fields(strings.TrimSpace(getenv("ADJUTANT_PROMPT_DONE_ARGS"))),
		PromptDoneTimeout: envDuration(getenv, "ADJUTANT_PROMPT_DONE_TIMEOUT", hook.DefaultTimeout),
	}

	if ref := strings.TrimSpace(getenv("ADJUTANT_CREDENTIAL_REF")); ref != "" {
		if err := cfg.useCredentialRef(ref); err != nil {
			return Config{}, err
		}
	}
	if cfg.LLMMaxRetries < 0 {
		cfg.LLMMaxRetries = 0
	}
	cfg.envTurnBudget = cfg.TurnBudget
	cfg.envSleepAfter = cfg.SleepAfter
	cfg.TLS = fallbackTLS
	cfg.FlowTemplate, cfg.FlowTemplateErr = worker.LoadTemplate(getenv)
	// Webhooks are fail-open: an invalid setting disables them (the runner
	// logs WebhookErr) instead of stopping the runner.
	cfg.Webhook, cfg.WebhookErr = webhook.LoadConfig(getenv, ReadSecretFile)
	return cfg, nil
}

// Finalize applies provider defaults and the local-mode loopback rewrite, and
// validates the resolved endpoint, key and model. Call it once after the
// (optional) Hive profile has been applied.
func (c *Config) Finalize() error {
	c.applyDefaultReasoningBudget()
	c.ApplyModelDefaults(c.OpenAIModel)
	if c.Provider == ProviderOpenAIChatGPT {
		if err := c.finalizeChatGPT(); err != nil {
			return err
		}
	}
	if c.Provider == ProviderXAI {
		if err := c.finalizeXAI(); err != nil {
			return err
		}
	}
	if c.OpenAIBaseURL == "" {
		switch c.Provider {
		case ProviderGoogle:
			c.OpenAIBaseURL = GoogleOpenAIBaseURL
		case ProviderAnthropic:
			c.OpenAIBaseURL = AnthropicBaseURL
		}
	}
	if c.OpenAIBaseURL == "" {
		return errors.New("ADJUTANT_OPENAI_BASE_URL is required")
	}
	if network.IsVsockURL(c.OpenAIBaseURL) {
		if err := c.finalizeVsock(); err != nil {
			return err
		}
		return c.checkLimits()
	}
	if err := ValidateBaseURL(c.OpenAIBaseURL); err != nil {
		return err
	}
	if c.Harness == "" {
		c.Harness = defaultHarness(c.Provider, c.OpenAIBaseURL)
	}
	if c.PlanUsage && (c.Harness != HarnessResponsesLoop || !isOpenAI(c.OpenAIBaseURL)) {
		return errors.New("ADJUTANT_OPENAI_PLAN_USAGE requires harness responses-loop and an api.openai.com base URL")
	}
	if c.PlanUsage && c.Provider != ProviderOpenAIChatGPT && c.OpenAIAPIKey != "" {
		if err := CheckPlanCredential(c.OpenAIAPIKey); err != nil {
			return keyError{fmt.Errorf("ADJUTANT_OPENAI_PLAN_USAGE: %w: %w", drain.ErrNoSignIn, err)}
		}
	}
	if c.LocalMode != "" {
		c.OpenAIBaseURL = RewriteLoopback(c.OpenAIBaseURL, HostGateway(c.LocalMode))
	}
	switch c.Provider {
	case ProviderGoogle:
		if c.OpenAIAPIKey == "" {
			return keyError{errors.New("ADJUTANT_PROVIDER=google requires ADJUTANT_OPENAI_API_KEY_FILE (or ADJUTANT_GOOGLE_API_KEY_FILE, or a credential_ref) pointing at a file containing only the Gemini API key")}
		}
	case ProviderAnthropic:
		if strings.HasPrefix(c.OpenAIAPIKey, "sk-ant-oat") {
			return errors.New("ADJUTANT_PROVIDER=anthropic refuses Claude subscription OAuth tokens (sk-ant-oat…); use a Console API key (docs/tos-compliance.md)")
		}
		if c.OpenAIAPIKey == "" && c.OpenAIBaseURL == AnthropicBaseURL {
			return keyError{errors.New("ADJUTANT_PROVIDER=anthropic requires ADJUTANT_ANTHROPIC_API_KEY_FILE (or a credential_ref) with the default base URL; only a custom gateway base URL may be keyless")}
		}
	}
	return c.checkLimits()
}

// defaultReasoningBudgetTokens is the thinking budget of a normal turn without
// ADJUTANT_REASONING_BUDGET_TOKENS.
const defaultReasoningBudgetTokens = 4096

// applyDefaultReasoningBudget drops the default reasoning budget (0 = not sent)
// when the output cap, from the environment or the profile, has no room for it.
// An explicit budget is kept.
func (c *Config) applyDefaultReasoningBudget() {
	if !c.reasoningBudgetDefault {
		return
	}
	c.ReasoningBudgetTokens = defaultReasoningBudgetTokens
	if c.MaxOutputTokens > 0 && c.MaxOutputTokens <= defaultReasoningBudgetTokens {
		c.ReasoningBudgetTokens = 0
	}
}

// ApplyModelDefaults sets the context window for model where none is
// configured, and lowers a configured one that is larger than the model's.
// Finalize calls it for OpenAIModel; call it again if the model comes from
// elsewhere (Hive's agent record).
func (c *Config) ApplyModelDefaults(model string) {
	if !c.ContextWindowSet {
		if catalog.IsGrok5(model) {
			c.ContextWindow = catalog.Grok5DefaultWindow
		}
		return
	}
	if limit := catalog.MaxWindow(model); limit > 0 && c.ContextWindow > limit {
		log.Printf("adjutant-native: warning: context window %d is larger than that of %s; using %d", c.ContextWindow, model, limit)
		c.ContextWindow = limit
	}
}

// checkLimits validates the context settings.
func (c *Config) checkLimits() error {
	if c.CompactThreshold <= 0 || c.CompactThreshold > 1 {
		return fmt.Errorf("ADJUTANT_COMPACT_THRESHOLD must be in (0, 1], got %v", c.CompactThreshold)
	}
	if c.ContextWindow <= 0 {
		return fmt.Errorf("ADJUTANT_CONTEXT_WINDOW must be positive, got %d", c.ContextWindow)
	}
	return nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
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

// finalizeChatGPT pins provider openai-chatgpt to the official endpoint and
// plan usage, and refuses everything that could send the request elsewhere or
// bill it as API usage: another base URL, settings the plan does not accept,
// and a credential that is not a ChatGPT access token.
func (c *Config) finalizeChatGPT() error {
	if c.OpenAIBaseURL != "" && strings.TrimRight(c.OpenAIBaseURL, "/") != OpenAIChatGPTBaseURL {
		return fmt.Errorf("%w: ADJUTANT_PROVIDER=%s only uses %s; ADJUTANT_OPENAI_BASE_URL cannot override it", ErrInvalidProvider, c.Provider, OpenAIChatGPTBaseURL)
	}
	if c.Harness != "" && c.Harness != HarnessResponsesLoop {
		return fmt.Errorf("%w: provider %s requires harness %s, got %q", ErrInvalidProvider, c.Provider, HarnessResponsesLoop, c.Harness)
	}
	if c.ExtraBody != nil || c.EchoReasoningContent || c.Temperature != nil || c.TopP != nil || c.MaxOutputTokens != 0 {
		return fmt.Errorf("%w: provider %s refuses extra_body, echo_reasoning_content, temperature, top_p and max_output_tokens", ErrInvalidProvider, c.Provider)
	}
	c.OpenAIBaseURL = OpenAIChatGPTBaseURL
	c.Harness = HarnessResponsesLoop
	c.PlanUsage = true
	if c.OpenAIAPIKeyFile == "" || c.OpenAIAPIKey == "" {
		return keyError{fmt.Errorf("ADJUTANT_PROVIDER=%s requires a credential_ref (or ADJUTANT_OPENAI_API_KEY_FILE) holding the ChatGPT access token: %w", c.Provider, drain.ErrNoSignIn)}
	}
	if err := CheckPlanCredential(c.OpenAIAPIKey); err != nil {
		return keyError{fmt.Errorf("ADJUTANT_PROVIDER=%s: %w: %w", c.Provider, drain.ErrNoSignIn, err)}
	}
	return nil
}

// finalizeXAI pins provider xai to the official endpoint and requires a key.
// There is no other source for it, such as the sign-in of the Grok CLI.
func (c *Config) finalizeXAI() error {
	if c.OpenAIBaseURL != "" && strings.TrimRight(c.OpenAIBaseURL, "/") != XAIBaseURL {
		return fmt.Errorf("%w: ADJUTANT_PROVIDER=%s only uses %s; no *_BASE_URL variable can override it (use openai-compatible for another endpoint)", ErrInvalidProvider, c.Provider, XAIBaseURL)
	}
	c.OpenAIBaseURL = XAIBaseURL
	if c.OpenAIAPIKey == "" {
		return keyError{errors.New("ADJUTANT_PROVIDER=xai requires XAI_API_KEY_FILE or XAI_API_KEY (or a credential_ref)")}
	}
	return nil
}

// expectedRuntimes returns the Hive agent runtimes accepted for raw, the value
// of ADJUTANT_EXPECTED_RUNTIME: exactly raw when set, else RuntimeAliases.
func expectedRuntimes(raw string) []string {
	if rt := strings.TrimSpace(raw); rt != "" {
		return []string{rt}
	}
	return slices.Clone(RuntimeAliases)
}

// NativeEnvNames lists, in precedence order, the variables that set the
// endpoint setting suffix (BASE_URL, MODEL, API_KEY, API_KEY_FILE, TLS_CA,
// TLS_CERT, TLS_KEY) for provider: the unified ADJUTANT_NATIVE_<suffix> first,
// then the provider-specific compat variable (ADJUTANT_ANTHROPIC_<suffix>,
// ADJUTANT_XAI_<suffix>, or ADJUTANT_GOOGLE_API_KEY_FILE), then ADJUTANT_OPENAI_<suffix>.
func NativeEnvNames(provider, suffix string) []string {
	names := []string{"ADJUTANT_NATIVE_" + suffix}
	switch provider {
	case ProviderAnthropic:
		names = append(names, "ADJUTANT_ANTHROPIC_"+suffix)
	case ProviderGoogle:
		if suffix == "API_KEY_FILE" {
			names = append(names, "ADJUTANT_GOOGLE_API_KEY_FILE")
		}
	case ProviderXAI:
		names = append(names, "ADJUTANT_XAI_"+suffix)
	}
	return append(names, "ADJUTANT_OPENAI_"+suffix)
}

// NativeEnv returns the first non-blank value of NativeEnvNames(provider, suffix).
func NativeEnv(getenv func(string) string, provider, suffix string) string {
	for _, name := range NativeEnvNames(provider, suffix) {
		if v := getenv(name); strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func keyLabel(provider string) string {
	if provider == ProviderAnthropic {
		return "anthropic"
	}
	return "openai"
}

// resolveChatGPTKey reads the ChatGPT access token for
// ADJUTANT_PROVIDER=openai-chatgpt. Only a file is accepted, because the
// keeper replaces the token every hour; a token in an env value is refused.
func resolveChatGPTKey(getenv func(string) string) (key, path string, err error) {
	path = strings.TrimSpace(NativeEnv(getenv, ProviderOpenAIChatGPT, "API_KEY_FILE"))
	if path == "" {
		if strings.TrimSpace(NativeEnv(getenv, ProviderOpenAIChatGPT, "API_KEY")) != "" {
			return "", "", fmt.Errorf("%w: ADJUTANT_PROVIDER=%s refuses ADJUTANT_NATIVE_API_KEY or ADJUTANT_OPENAI_API_KEY in an env value; use a credential_ref or ADJUTANT_NATIVE_API_KEY_FILE", ErrInvalidProvider, ProviderOpenAIChatGPT)
		}
		// A credential_ref (env or Hive profile) may still supply the token;
		// Finalize reports a missing one.
		return "", "", nil
	}
	key, err = ReadSecretFile(path)
	if err != nil {
		return "", "", keyError{fmt.Errorf("chatgpt access token: %w: %w", drain.ErrNoSignIn, err)}
	}
	return key, path, nil
}

// resolveXAIKey reads the API key for ADJUTANT_PROVIDER=xai. A file wins over
// a value, but ADJUTANT_OPENAI_* counts only if no other variable names a key:
// an OpenAI key file must not replace XAI_API_KEY and go to xAI.
func resolveXAIKey(getenv func(string) string) (key, path string, err error) {
	for _, prefixes := range [][]string{{"ADJUTANT_NATIVE_", "ADJUTANT_XAI_", "XAI_"}, {"ADJUTANT_OPENAI_"}} {
		first := func(suffix string) string {
			for _, prefix := range prefixes {
				if v := strings.TrimSpace(getenv(prefix + suffix)); v != "" {
					return v
				}
			}
			return ""
		}
		if path = first("API_KEY_FILE"); path != "" {
			if key, err = ReadSecretFile(path); err != nil {
				return "", "", keyError{fmt.Errorf("xai api key: %w", err)}
			}
			return key, path, nil
		}
		if key = first("API_KEY"); key != "" {
			return key, "", nil
		}
	}
	// A credential_ref may still supply the key; Finalize reports a missing one.
	return "", "", nil
}

// resolveGoogleKey reads the Gemini API key for ADJUTANT_PROVIDER=google.
// Only file-based keys are accepted (ADJUTANT_NATIVE_API_KEY_FILE, or the
// compat ADJUTANT_GOOGLE_API_KEY_FILE and ADJUTANT_OPENAI_API_KEY_FILE); a key
// in an env value is refused.
func resolveGoogleKey(getenv func(string) string) (key, path string, err error) {
	path = strings.TrimSpace(NativeEnv(getenv, ProviderGoogle, "API_KEY_FILE"))
	if path == "" {
		if strings.TrimSpace(NativeEnv(getenv, ProviderGoogle, "API_KEY")) != "" {
			return "", "", errors.New("ADJUTANT_PROVIDER=google refuses ADJUTANT_NATIVE_API_KEY or ADJUTANT_OPENAI_API_KEY in an env value; mount the key as a 0600 file and set ADJUTANT_NATIVE_API_KEY_FILE (or ADJUTANT_GOOGLE_API_KEY_FILE)")
		}
		// A credential_ref (env or Hive profile) may still supply the key;
		// Finalize reports a missing key.
		return "", "", nil
	}
	key, err = ReadSecretFile(path)
	if err != nil {
		return "", "", keyError{fmt.Errorf("google api key: %w", err)}
	}
	return key, path, nil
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

func envBool(getenv func(string) string, key string, def bool) (bool, error) {
	v := strings.TrimSpace(getenv(key))
	if v == "" {
		return def, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%s must be a boolean (true/false), got %q", key, v)
	}
	return b, nil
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

// envIsInt reports whether envInt reads key rather than its default.
func envIsInt(getenv func(string) string, key string) bool {
	_, err := strconv.Atoi(strings.TrimSpace(getenv(key)))
	return err == nil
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
		log.Printf("adjutant-native: warning: ADJUTANT_WORKER_TIMEOUT=%q is not a duration; using the default %s", v, DefaultWorkerTimeout)
		return DefaultWorkerTimeout
	}
	if d < 0 {
		log.Printf("adjutant-native: warning: ADJUTANT_WORKER_TIMEOUT=%s is negative; using the default %s", d, DefaultWorkerTimeout)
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

// envPositiveDuration is envDuration for limits that cannot be switched off.
func envPositiveDuration(getenv func(string) string, key string, def time.Duration) time.Duration {
	if d := envDuration(getenv, key, def); d > 0 {
		return d
	}
	return def
}

// StateDirFromEnv is ADJUTANT_STATE_DIR, "/state" by default. The runner
// needs it at boot, before the rest of the configuration, to latch a stored
// Flow hold.
func StateDirFromEnv(getenv func(string) string) string {
	return envString(getenv, "ADJUTANT_STATE_DIR", defaultStateDir)
}
