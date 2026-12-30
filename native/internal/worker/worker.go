// SPDX-License-Identifier: Apache-2.0

// Package worker fetches the Flow work item assigned to a one-shot ephemeral
// worker VM (Flow v0.13 runtime spawn_worker) and renders it as a prompt. The acp
// and openai modules hold the same copy of this package.
package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ExitSignIn is the exit code of a worker that stopped because the provider
// refused its sign-in or API key, or because its sign-in is missing (EX_NOPERM
// of sysexits.h). A new worker fails the same way until someone fixes that.
const ExitSignIn = 77

// ExitLimitReached is the exit code of a worker that stopped because the
// provider's rate limit, quota or capacity is used up (check.LimitReached of
// --check). Flow can give the work item to a worker on another account.
const ExitLimitReached = 80

// callTimeout bounds each individual flow CLI invocation.
const callTimeout = 30 * time.Second

// maxHistoryEntries caps transition history rendered into the prompt.
const maxHistoryEntries = 10

// Options controls how the flow CLI is invoked.
type Options struct {
	// FlowBin is the flow CLI executable (default "flow").
	FlowBin string
	// WorkItemID is the assigned work item (required).
	WorkItemID string
	// InstanceID optionally overrides the item's instance_id.
	InstanceID string
	// Attempts bounds retries of the required item fetch on transient errors.
	Attempts int
	// Interval is the delay between retries.
	Interval time.Duration
	// Logf receives concise diagnostics; may be nil.
	Logf func(string, ...any)
}

// WorkItem is the subset of Flow's WorkItemResponse used by the worker.
type WorkItem struct {
	ID            string         `json:"id"`
	InstanceID    string         `json:"instance_id"`
	Title         string         `json:"title"`
	Description   string         `json:"description"`
	CurrentStepID string         `json:"current_step_id"`
	Priority      string         `json:"priority"`
	Assignee      string         `json:"assignee"`
	Fields        map[string]any `json:"fields"`
	// DueAt is the item's due (release) date (RFC 3339), empty if it has none.
	// It is shown in the prompt for context and is not a time limit.
	DueAt string `json:"due_at,omitempty"`
}

// Deadline is when a worker that starts at start has to be done: start plus
// the item's time_budget field, a duration ("90m", "1h30m") or a number of
// minutes. It is zero if the item has none. due_at is the item's release date,
// not a time limit, and is left out. ignored describes a time_budget that cannot
// be read; it is left out too.
func (it WorkItem) Deadline(start time.Time) (deadline time.Time, ignored []string) {
	v, ok := it.Fields["time_budget"]
	if !ok || v == nil {
		return time.Time{}, nil
	}
	d, ok := timeBudget(v)
	if !ok {
		return time.Time{}, []string{fmt.Sprintf("time_budget %s is not a positive duration or number of minutes", fieldString(v))}
	}
	return start.Add(d), nil
}

// timeBudget reads a time_budget field: a duration or a number of minutes.
func timeBudget(v any) (time.Duration, bool) {
	var d time.Duration
	switch t := v.(type) {
	case float64:
		d = time.Duration(t * float64(time.Minute))
	case string:
		s := strings.TrimSpace(t)
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			d = time.Duration(f * float64(time.Minute))
		} else if d, err = time.ParseDuration(s); err != nil {
			return 0, false
		}
	default:
		return 0, false
	}
	return d, d > 0
}

// Transition is one entry of `flow items history --json`.
type Transition struct {
	FromStepID   string `json:"from_step_id"`
	ToStepID     string `json:"to_step_id"`
	TransitionID string `json:"transition_id"`
	TriggeredBy  string `json:"triggered_by"`
	Reason       string `json:"reason"`
	Comment      string `json:"comment"`
	Timestamp    string `json:"timestamp"`
}

// Integration is one instance integration config (only non-sensitive keys are rendered).
type Integration struct {
	AdapterType string         `json:"adapter_type"`
	Config      map[string]any `json:"config"`
}

// Instance is the subset of Flow's InstanceResponse used by the worker.
type Instance struct {
	ID                 string        `json:"id"`
	Name               string        `json:"name"`
	TemplateID         string        `json:"template_id"`
	Status             string        `json:"status"`
	IntegrationConfigs []Integration `json:"integration_configs"`
}

// Attachment is one file attached to a work item. It has no field for Flow's
// signed links, so they cannot reach a prompt, a log or a report.
type Attachment struct {
	ID          string
	WorkItemID  string
	Filename    string
	ContentType string
	SizeBytes   int64
}

// Context is everything the worker knows about its assignment.
type Context struct {
	Item     WorkItem
	History  []Transition
	Instance *Instance
	// Template is the Flow template of the item. FetchContext leaves it empty.
	Template Template
	// Attachments are the files attached to the item, without signed links.
	// FetchContext leaves them empty; the runner reads them with its Flow
	// client (flowclient.ItemAttachmentsFromEnv).
	Attachments []Attachment
	// AttachmentsUnavailable tells that the attachment list could not be read.
	// The prompt then says so, and the worker goes ahead (fail open).
	AttachmentsUnavailable bool
}

// ErrInvalidResponse marks flow output that could not be decoded.
var ErrInvalidResponse = errors.New("invalid flow response")

// FetchContext loads the work item (required, bounded retry on transient
// errors) plus best-effort history and instance metadata. Credentials are
// inherited from the environment (FLOW_*); nothing secret goes in argv.
func FetchContext(ctx context.Context, opts Options) (Context, error) {
	logf := opts.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	if strings.TrimSpace(opts.WorkItemID) == "" {
		return Context{}, errors.New("work item id is required")
	}
	bin := opts.FlowBin
	if bin == "" {
		bin = "flow"
	}
	attempts := opts.Attempts
	if attempts < 1 {
		attempts = 1
	}

	var out Context
	var lastErr error
	for i := 0; i < attempts; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				return Context{}, ctx.Err()
			case <-time.After(opts.Interval):
			}
		}
		raw, err := runFlow(ctx, bin, "items", "get", opts.WorkItemID, "--json")
		if err == nil {
			if jerr := json.Unmarshal(raw, &out.Item); jerr != nil || out.Item.ID == "" || out.Item.CurrentStepID == "" {
				return Context{}, fmt.Errorf("%w: items get %s: %v", ErrInvalidResponse, opts.WorkItemID, jerr)
			}
			lastErr = nil
			break
		}
		lastErr = err
		if ctx.Err() != nil || !isTransient(err) {
			return Context{}, fmt.Errorf("flow items get %s: %w", opts.WorkItemID, err)
		}
		logf("flow items get %s failed (attempt %d/%d, retrying): %v", opts.WorkItemID, i+1, attempts, err)
	}
	if lastErr != nil {
		return Context{}, fmt.Errorf("flow items get %s: %w", opts.WorkItemID, lastErr)
	}

	if raw, err := runFlow(ctx, bin, "items", "history", opts.WorkItemID, "--json"); err != nil {
		logf("flow items history %s unavailable (continuing): %v", opts.WorkItemID, err)
	} else if err := json.Unmarshal(raw, &out.History); err != nil {
		logf("flow items history %s undecodable (continuing): %v", opts.WorkItemID, err)
		out.History = nil
	}

	instanceID := strings.TrimSpace(opts.InstanceID)
	if instanceID == "" {
		instanceID = out.Item.InstanceID
	}
	if instanceID != "" {
		if raw, err := runFlow(ctx, bin, "instances", "get", instanceID, "--json"); err != nil {
			logf("flow instances get %s unavailable (continuing): %v", instanceID, err)
		} else {
			var inst Instance
			if err := json.Unmarshal(raw, &inst); err != nil {
				logf("flow instances get %s undecodable (continuing): %v", instanceID, err)
			} else {
				if inst.ID == "" {
					inst.ID = instanceID
				}
				out.Instance = &inst
			}
		}
	}
	return out, nil
}

// flowError carries a failed flow invocation's exit status and stderr summary.
type flowError struct {
	msg string
	err error
}

func (e *flowError) Error() string { return e.msg }
func (e *flowError) Unwrap() error { return e.err }

var apiStatusRE = regexp.MustCompile(`API (\d{3})`)

// isTransient reports whether a failed call is worth retrying: transport
// failures and 5xx/429 responses are; other 4xx (auth, not found) are not.
func isTransient(err error) bool {
	var fe *flowError
	if !errors.As(err, &fe) {
		return false
	}
	var execErr *exec.Error
	if errors.As(fe.err, &execErr) {
		return false // binary missing
	}
	if m := apiStatusRE.FindStringSubmatch(fe.msg); m != nil {
		return m[1][0] == '5' || m[1] == "429" || m[1] == "408"
	}
	return true
}

func runFlow(ctx context.Context, bin string, args ...string) ([]byte, error) {
	callCtx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	full := append([]string{"-l", "disabled"}, args...)
	cmd := flowCommand(callCtx, bin, full...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(lastLine(stderr.String()))
		if detail == "" {
			detail = err.Error()
		}
		return nil, &flowError{msg: detail, err: err}
	}
	return stdout.Bytes(), nil
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

// FormatPrompt renders the assignment and ephemeral-worker instructions.
func FormatPrompt(c Context) string {
	it, tpl := c.Item, c.Template.withDefaults()
	var b strings.Builder
	b.WriteString("# Assigned Flow Work Item\n\n")
	row := func(k, v string) {
		if strings.TrimSpace(v) != "" {
			fmt.Fprintf(&b, "- **%s:** `%s`\n", k, v)
		}
	}
	row("Work item", it.ID)
	instanceID := it.InstanceID
	if c.Instance != nil && c.Instance.ID != "" {
		instanceID = c.Instance.ID
	}
	row("Instance", instanceID)
	if c.Instance != nil {
		row("Instance name", c.Instance.Name)
		row("Template", c.Instance.TemplateID)
		for _, ic := range c.Instance.IntegrationConfigs {
			if ic.AdapterType == "combine" && !tpl.NoGit {
				if repo, ok := ic.Config["repo"].(string); ok {
					row("Combine repo", repo)
				}
			}
		}
	}
	if it.Title != "" {
		fmt.Fprintf(&b, "- **Title:** %s\n", it.Title)
	}
	row("Priority", it.Priority)
	row("Current step", it.CurrentStepID)
	row("Assignee", it.Assignee)
	row("Due at", it.DueAt)

	keys := make([]string, 0, len(it.Fields))
	for k := range it.Fields {
		if tpl.NoGit && (k == "base_branch" || k == "combine_branch") {
			continue
		}
		keys = append(keys, k)
	}
	if len(keys) > 0 {
		b.WriteString("\n## Fields\n\n")
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, "- `%s`: %s\n", k, fieldString(it.Fields[k]))
		}
	}

	if strings.TrimSpace(it.Description) != "" {
		b.WriteString("\n## Description\n\n")
		b.WriteString(strings.TrimSpace(it.Description))
		b.WriteString("\n")
	}

	b.WriteString(formatAttachments(c))

	if len(c.History) > 0 {
		hist := c.History
		if len(hist) > maxHistoryEntries {
			hist = hist[len(hist)-maxHistoryEntries:]
		}
		b.WriteString("\n## Recent Transitions\n\n")
		for _, h := range hist {
			fmt.Fprintf(&b, "- %s `%s` (%s -> %s) by %s", h.Timestamp, h.TransitionID, h.FromStepID, h.ToStepID, orDash(h.TriggeredBy))
			if note := firstNonEmpty(h.Reason, h.Comment); note != "" {
				fmt.Fprintf(&b, ": %s", note)
			}
			b.WriteString("\n")
		}
		if tpl.sentBack(c.History) {
			b.WriteString("\nThis item was sent back for rework: address every rejection reason above.\n")
		}
	}

	b.WriteString("\n## Ephemeral Worker Instructions\n\n")
	b.WriteString("You are a one-shot ephemeral Flow worker. Execute this single work item directly; there is no chat loop.\n\n")
	b.WriteString("- Do NOT run `sharkfin watch` or wait for chat input.\n")
	b.WriteString(reportInstruction)
	if tpl.NoGit {
		b.WriteString("- There is no git repository for this item. Deliver the result the way the description and your role instructions say.\n")
		b.WriteString("- Deliver it BEFORE the hand-in: the VM is torn down right after it, and everything left in the VM is lost.\n")
		fmt.Fprintf(&b, "- Hand the item in as your final action: `flow items transition %s --transition %s`.\n", it.ID, tpl.HandIn)
		return b.String()
	}
	base := fieldOr(it.Fields, "base_branch", "master")
	branch := fieldOr(it.Fields, "combine_branch", "")
	if branch != "" {
		fmt.Fprintf(&b, "- In `/workspace`, check out `%s` if it exists on `origin` (rework), otherwise create it from `origin/%s`.\n", branch, base)
	} else {
		fmt.Fprintf(&b, "- In `/workspace`, create a feature branch from `origin/%s`.\n", base)
	}
	b.WriteString("- Implement the specification and run the repository's verification/CI suite (`mise run ...`) until it passes.\n")
	b.WriteString("- Commit cleanly (no secrets, no internal hostnames) and push the branch to Combine `origin`.\n")
	fmt.Fprintf(&b, "- Flow refuses the hand-in unless the item's `combine_branch` names your pushed branch. If it is not set or differs, set it: `flow items update %s --fields-patch '{\"combine_branch\":\"<branch>\"}'` (keeps the other fields; also set `base_branch` if yours differs).\n", it.ID)
	fmt.Fprintf(&b, "- Submit for review as your final action: `flow items transition %s --transition %s`. The VM is torn down right after.\n", it.ID, tpl.HandIn)
	b.WriteString("- Never approve your own `publish_gate`.\n")
	return b.String()
}

func fieldString(v any) string {
	switch t := v.(type) {
	case string:
		return "`" + t + "`"
	case nil:
		return "—"
	default:
		raw, err := json.Marshal(t)
		if err != nil {
			return fmt.Sprint(t)
		}
		return "`" + string(raw) + "`"
	}
}

func fieldOr(fields map[string]any, key, def string) string {
	if s, ok := fields[key].(string); ok && strings.TrimSpace(s) != "" {
		return strings.TrimSpace(s)
	}
	return def
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func orDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}
