// SPDX-License-Identifier: Apache-2.0

package hive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	hivev1 "github.com/Work-Fort/Proto/gen/go/workfort/hive/v1"

	"github.com/Work-Fort/Adjutant/acp/internal/config"
)

const maxResponseBytes = 4 << 20

// ErrRuntimeMismatch indicates Hive assigned a different runtime than expected.
var ErrRuntimeMismatch = errors.New("hive runtime mismatch")

// AgentInfo is the subset of Hive's /v1/agents/me payload used at startup.
type AgentInfo struct {
	Name    string `json:"Name"`
	Runtime string `json:"Runtime"`
	Model   string `json:"Model"`
}

// AgentIdentity is the caller identity block inside ProvisioningResponse.
type AgentIdentity struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	TeamID   string `json:"team_id"`
	Model    string `json:"model,omitempty"`
	Runtime  string `json:"runtime,omitempty"`
	Provider string `json:"provider,omitempty"`
	// Project is the name of the agent's project, empty when it has none.
	Project string `json:"project,omitempty"`
	// Wakeable is true when Hive keeps a wake spec for the agent, so that a
	// Flow wake starts its stopped VM again (see ProvisioningResponse.CanWake).
	Wakeable *bool `json:"wakeable,omitempty"`
}

// ProvisioningBasePrompt is a Hive base prompt profile (Hive v0.12.0+) that
// applies to the caller, ordered by ascending Priority.
type ProvisioningBasePrompt struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Priority int    `json:"priority"`
	Content  string `json:"content"`
}

// CurrentAssignment is the active workflow lease returned in ProvisioningResponse.
type CurrentAssignment struct {
	Role           string    `json:"role"`
	Project        string    `json:"project"`
	WorkflowID     string    `json:"workflow_id"`
	LeaseExpiresAt time.Time `json:"lease_expires_at"`
}

// Document holds markdown content attached to a role or an agent.
// Hive serializes Document fields in PascalCase.
type Document struct {
	ID        string    `json:"ID"`
	Kind      string    `json:"Kind"`
	Title     string    `json:"Title"`
	Content   string    `json:"Content"`
	RoleID    string    `json:"RoleID"`
	AgentID   string    `json:"AgentID"`
	CreatedAt time.Time `json:"CreatedAt"`
	UpdatedAt time.Time `json:"UpdatedAt"`
	// TeamID, AuthorID and UpdatedBy are only set on team memory documents
	// (AuthorID and UpdatedBy also on organization and project memory). The
	// latter two are agent IDs, not names.
	TeamID string `json:"TeamID,omitempty"`
	// ProjectID is only set on project memory documents.
	ProjectID string `json:"ProjectID,omitempty"`
	AuthorID  string `json:"AuthorID,omitempty"`
	UpdatedBy string `json:"UpdatedBy,omitempty"`
}

// ProvisioningChainEntry is one link in a role inheritance chain (leaf to root).
type ProvisioningChainEntry struct {
	Role      string     `json:"role"`
	Documents []Document `json:"documents"`
}

// ProvisioningRoleGroup holds a single role assignment's inheritance chain.
type ProvisioningRoleGroup struct {
	Priority int                      `json:"priority"`
	Chain    []ProvisioningChainEntry `json:"chain"`
}

// ReferenceCounts is the number of reference documents per memory level. Hive
// leaves them out of provisioning; agents find them with `hive memory search`.
type ReferenceCounts struct {
	Org     int `json:"org"`
	Team    int `json:"team"`
	Project int `json:"project"`
	// Agent counts the agent's own documents.
	Agent int `json:"memory"`
}

// ProvisioningResponse is returned by GET /v1/agents/me/provisioning.
type ProvisioningResponse struct {
	Agent             AgentIdentity           `json:"agent"`
	CurrentAssignment *CurrentAssignment      `json:"current_assignment,omitempty"`
	Roles             []ProvisioningRoleGroup `json:"roles"`
	Memory            []Document              `json:"memory"`
	// TeamMemory is shared by the agent's team, most recently updated first.
	// It is nil with Hive servers older than v0.19.0.
	TeamMemory []Document `json:"team_memory,omitempty"`
	// OrgMemory is shared by the whole organization and ProjectMemory by the
	// agent's project, both most recently updated first. They are nil when
	// empty and with Hive servers that do not send them.
	OrgMemory     []Document               `json:"org_memory,omitempty"`
	ProjectMemory []Document               `json:"project_memory,omitempty"`
	BasePrompts   []ProvisioningBasePrompt `json:"base_prompts"`
	// ReferenceCounts is all zero with Hive servers older than v0.53.0.
	ReferenceCounts ReferenceCounts `json:"reference_counts"`
	// MemoryDisabled is true when the agent's team or project turned Hive
	// memory off: Hive then sends no memory at any level and refuses memory
	// writes, so the prompt says nothing about memory. It is false with Hive
	// servers that do not send it.
	MemoryDisabled bool `json:"memory_disabled,omitempty"`
	// Profile is the resolved effective profile, nil when none resolves (env
	// config applies). It may carry base_url and credential_ref and must never
	// reach Sharkfin or the system prompt.
	Profile *config.Profile `json:"profile,omitempty"`
	// ToolBindings are the tool accounts granted to the agent (Hive v0.100.0+),
	// nil without a grant and with older Hive servers. They name where a tool
	// finds its credential, never the credential itself.
	ToolBindings ToolBindings `json:"tool_bindings,omitempty"`
	// ScopeFallback is true when the provisioning endpoint answered HTTP 403
	// and the answer comes from /v1/agents/me: the identity lacks the
	// provisioning scope. It is never read from Hive.
	ScopeFallback bool `json:"-"`
	// Handoff is the agent's note from before its last restart. It is not part
	// of FormatProvisioning: it may only be shown until it was resumed once.
	Handoff *HandoffNote `json:"handoff,omitempty"`
	// HandoffContextRef is the session's writer proof for handoff notes
	// (Hive binds it to the agent, this session and the agent's
	// authorization generation). SECRET: it stays in the runner and goes only
	// into the runner's own PUT /v1/agents/me/handoff, never into the agent's
	// or any child's environment, a URL, an argument, a log, a prompt or a
	// note. Empty from an older Hive.
	HandoffContextRef string `json:"-"`
	// AgentPause is the agent's pause state at boot, nil from an older Hive and
	// without the provisioning scope. PauseWatcher follows it from there.
	AgentPause *hivev1.AgentPauseState `json:"-"`
	// ShutdownHandoffPrompt asks the agent to write that note.
	ShutdownHandoffPrompt string `json:"shutdown_handoff_prompt,omitempty"`
	// Wakeable is true when Hive keeps a wake spec for the agent (see CanWake).
	Wakeable *bool `json:"wakeable,omitempty"`

	// The fields below echo how Hive composed the memory for the model the
	// agent runs. They are all empty or zero with Hive servers that predate
	// them. They are logged, never put in the prompt.
	Model              string       `json:"model,omitempty"`
	Tier               string       `json:"tier,omitempty"`
	ContextWindow      int          `json:"context_window,omitempty"`
	MemoryBudgetTokens int          `json:"memory_budget_tokens,omitempty"`
	MemoryTokens       int          `json:"memory_tokens,omitempty"`
	ScaffoldDropped    DroppedCount `json:"scaffold_dropped,omitempty"`
}

// CanWake reports whether Hive says that the agent can be woken from a stopped
// VM: "wakeable": true at the top level or in "agent". A Hive that does not
// say so (older servers, or no wake spec) means no.
func (p ProvisioningResponse) CanWake() bool {
	if p.Wakeable != nil {
		return *p.Wakeable
	}
	return p.Agent.Wakeable != nil && *p.Agent.Wakeable
}

// DroppedCount is how many scaffold parts Hive dropped. It reads either a
// number or a list (its length).
type DroppedCount int

// UnmarshalJSON implements json.Unmarshaler.
func (d *DroppedCount) UnmarshalJSON(b []byte) error {
	var n int
	if json.Unmarshal(b, &n) == nil {
		*d = DroppedCount(n)
		return nil
	}
	var l []json.RawMessage
	if err := json.Unmarshal(b, &l); err != nil {
		return fmt.Errorf("scaffold_dropped: want a number or a list: %w", err)
	}
	*d = DroppedCount(len(l))
	return nil
}

// ProvisioningQuery says which model the agent really runs, so that Hive
// composes the memory for it. The zero value sends no parameter (Hive uses the
// profile's model).
type ProvisioningQuery struct {
	Model         string
	ContextWindow int // <= 0: not sent
}

// Values is the query string of q, "" when empty.
func (q ProvisioningQuery) Values() string {
	v := url.Values{}
	if m := strings.TrimSpace(q.Model); m != "" {
		v.Set("model", m)
	}
	if q.ContextWindow > 0 {
		v.Set("context_window", strconv.Itoa(q.ContextWindow))
	}
	return v.Encode()
}

// LogLine is the one-line summary of how Hive composed the memory.
func (p ProvisioningResponse) LogLine() string {
	return fmt.Sprintf("model=%q tier=%q context_window=%d memory_budget_tokens=%d memory_tokens=%d scaffold_dropped=%d",
		p.Model, p.Tier, p.ContextWindow, p.MemoryBudgetTokens, p.MemoryTokens, int(p.ScaffoldDropped))
}

// FetchMe queries Hive /v1/agents/me with bounded retry for cold-start DNS/daemon
// races and verifies that the assigned runtime matches expectedRuntime (when set).
func FetchMe(ctx context.Context, baseURL, token string, tlsCfg config.TLSConfig, attempts int, interval time.Duration, expectedRuntimes ...string) (AgentInfo, error) {
	httpClient, err := newHTTPClient(tlsCfg)
	if err != nil {
		return AgentInfo{}, err
	}

	endpoint := strings.TrimRight(baseURL, "/") + "/v1/agents/me"
	_, body, err := fetchWithRetry(ctx, httpClient, endpoint, token, attempts, interval)
	if err != nil {
		return AgentInfo{}, err
	}

	info, err := decodeAgentInfo(body)
	if err != nil {
		return AgentInfo{}, fmt.Errorf("decode response: %w", err)
	}
	if err := checkRuntime(info.Runtime, expectedRuntimes); err != nil {
		return info, err
	}
	return info, nil
}

// FetchProvisioning queries Hive /v1/agents/me/provisioning with bounded retry,
// falling back to /v1/agents/me on HTTP 403/404 when scoped tokens lack
// role:read/memory:read or the server predates provisioning.
func FetchProvisioning(ctx context.Context, baseURL, token string, tlsCfg config.TLSConfig, attempts int, interval time.Duration, expectedRuntimes ...string) (ProvisioningResponse, error) {
	return FetchProvisioningFor(ctx, baseURL, token, tlsCfg, attempts, interval, ProvisioningQuery{}, expectedRuntimes...)
}

// FetchProvisioningFor is FetchProvisioning with the model the agent runs.
func FetchProvisioningFor(ctx context.Context, baseURL, token string, tlsCfg config.TLSConfig, attempts int, interval time.Duration, q ProvisioningQuery, expectedRuntimes ...string) (ProvisioningResponse, error) {
	return fetchProvisioningFor(ctx, baseURL, token, tlsCfg, attempts, interval, q, true, expectedRuntimes...)
}

// RefreshProvisioningFor is FetchProvisioningFor for a runner that booted on
// the full provisioning answer: HTTP 403 then means Hive revoked the
// authorization, so it is returned as an error (AuthorizationRejected) instead
// of falling back to /v1/agents/me.
func RefreshProvisioningFor(ctx context.Context, baseURL, token string, tlsCfg config.TLSConfig, attempts int, interval time.Duration, q ProvisioningQuery, expectedRuntimes ...string) (ProvisioningResponse, error) {
	return fetchProvisioningFor(ctx, baseURL, token, tlsCfg, attempts, interval, q, false, expectedRuntimes...)
}

func fetchProvisioningFor(ctx context.Context, baseURL, token string, tlsCfg config.TLSConfig, attempts int, interval time.Duration, q ProvisioningQuery, fallback403 bool, expectedRuntimes ...string) (ProvisioningResponse, error) {
	httpClient, err := newHTTPClient(tlsCfg)
	if err != nil {
		return ProvisioningResponse{}, err
	}

	endpoint := strings.TrimRight(baseURL, "/") + "/v1/agents/me/provisioning"
	if qs := q.Values(); qs != "" {
		endpoint += "?" + qs
	}
	statusCode, body, err := fetchWithRetry(ctx, httpClient, endpoint, token, attempts, interval)
	if err != nil {
		if statusCode == http.StatusForbidden && fallback403 || statusCode == http.StatusNotFound {
			log.Printf("hive: %s returned HTTP %d; falling back to /v1/agents/me. No profile: this identity lacks the provisioning scope, so the profile set in Hive is NOT applied and env config is used", endpoint, statusCode)
			info, meErr := FetchMe(ctx, baseURL, token, tlsCfg, attempts, interval, expectedRuntimes...)
			if meErr != nil {
				return ProvisioningResponse{}, meErr
			}
			return ProvisioningResponse{
				Agent: AgentIdentity{
					Name:    info.Name,
					Runtime: info.Runtime,
					Model:   info.Model,
				},
				ScopeFallback: statusCode == http.StatusForbidden,
			}, nil
		}
		return ProvisioningResponse{}, err
	}

	prov, err := decodeProvisioning(body)
	if err != nil {
		return ProvisioningResponse{}, fmt.Errorf("decode provisioning response: %w", err)
	}
	if err := checkRuntime(prov.Agent.Runtime, expectedRuntimes); err != nil {
		return prov, err
	}
	return prov, nil
}

// checkRuntime returns ErrRuntimeMismatch when accepted contains at least one
// non-empty runtime and got matches none of them. Empty entries are ignored, so
// an empty or all-blank list disables the check.
func checkRuntime(got string, accepted []string) error {
	var want []string
	for _, rt := range accepted {
		if rt == "" {
			continue
		}
		if got == rt {
			return nil
		}
		want = append(want, rt)
	}
	if len(want) == 0 {
		return nil
	}
	if len(want) == 1 {
		return fmt.Errorf("%w: got %q, want %q", ErrRuntimeMismatch, got, want[0])
	}
	return fmt.Errorf("%w: got %q, want one of %q", ErrRuntimeMismatch, got, want)
}

func newHTTPClient(tlsCfg config.TLSConfig) (*http.Client, error) {
	transport := &http.Transport{}
	if tlsCfg.Enabled() {
		tc, err := config.BuildTLSConfig(tlsCfg)
		if err != nil {
			return nil, err
		}
		transport.TLSClientConfig = tc
	}
	return &http.Client{
		Transport: transport,
		Timeout:   10 * time.Second,
	}, nil
}

func fetchWithRetry(ctx context.Context, client *http.Client, endpoint, token string, attempts int, interval time.Duration) (int, []byte, error) {
	if attempts < 1 {
		attempts = 1
	}

	var lastStatus int
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		statusCode, body, retryable, err := fetchOnce(ctx, client, endpoint, token)
		if err == nil {
			return statusCode, body, nil
		}
		lastStatus = statusCode
		lastErr = err
		if !retryable || attempt == attempts {
			break
		}
		select {
		case <-ctx.Done():
			return lastStatus, nil, ctx.Err()
		case <-time.After(interval):
		}
	}
	return lastStatus, nil, fmt.Errorf("fetch %s after %d attempt(s): %w", endpoint, attempts, lastErr)
}

func fetchOnce(ctx context.Context, client *http.Client, endpoint, token string) (int, []byte, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, nil, false, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, true, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		// HTTP 401 and 403 are Hive's answer even when the body is cut off:
		// retrying could get a 200 and erase the rejection.
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return resp.StatusCode, body, false, &HTTPError{Status: resp.StatusCode, Body: string(body)}
		}
		return resp.StatusCode, nil, true, err
	}

	if resp.StatusCode >= 500 {
		return resp.StatusCode, body, true, &HTTPError{Status: resp.StatusCode, Body: string(body)}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, body, false, &HTTPError{Status: resp.StatusCode, Body: string(body)}
	}
	return resp.StatusCode, body, false, nil
}

// HTTPError is an answer of Hive's agent endpoints that is not a success.
type HTTPError struct {
	Status int
	Body   string
}

func (e *HTTPError) Error() string { return fmt.Sprintf("HTTP %d: %s", e.Status, e.Body) }

// AuthorizationRejected reports whether err is Hive refusing the agent's
// credential or permissions (HTTP 401 or 403). Unlike an outage it does not
// go away by retrying.
func AuthorizationRejected(err error) bool {
	var h *HTTPError
	return errors.As(err, &h) && (h.Status == http.StatusUnauthorized || h.Status == http.StatusForbidden)
}
