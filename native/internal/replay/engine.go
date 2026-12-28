// SPDX-License-Identifier: Apache-2.0

package replay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/hive"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
	"github.com/Work-Fort/Adjutant/native/internal/loop"
)

// BaseSystemPrompt precedes the provisioning in every arm.
const BaseSystemPrompt = "You are a WorkFort agent. Use the bash tool to act and follow the rules you are given."

const handoffMaxBytes = 16384

// ErrBudget means a usage ceiling was reached, or a request had no output
// limit, before a model attempt was sent.
var ErrBudget = errors.New("replay usage ceiling reached")

// Limits are hard ceilings checked before every model attempt (0 = none).
// They bound token volume and request count, not cost in money.
type Limits struct {
	MaxTotalTokens int
	MaxRequests    int
}

// Controls describe the sampling and cache setup of a run.
type Controls struct {
	// Temperature is sent with every request; nil (null in results) when it
	// is not sent, as with a ChatGPT plan, which refuses it.
	Temperature           *float64 `json:"temperature"`
	SeedSupported         bool     `json:"seed_supported"`
	CacheRAMDisabled      *bool    `json:"cache_ram_disabled"` // null when unknown
	CacheMetricsAvailable bool     `json:"cache_metrics_available"`
}

// Options configure Run.
type Options struct {
	Model     string
	Completer loop.Completer
	// Config is the loop configuration; Workspace is never used because every
	// tool call is intercepted. MaxOutputTokens must be above 0.
	Config   config.Config
	Arms     []string // limit to these arms; empty = each scenario's arm_order
	Limits   Limits
	Controls Controls
	// Now measures latency; nil = time.Now.
	Now func() time.Time
}

// Refresh kinds.
const (
	RefreshBoot    = "boot"
	RefreshCompact = "compact"
	RefreshRestart = "restart"
	// RefreshHandoff is the refresh the runner makes before it summarizes the
	// conversation for a restart.
	RefreshHandoff = "handoff"
)

// Supplied document sources.
const (
	SourceBoot            = "boot"
	SourceCompactRefresh  = "compact_refresh"
	SourceRestartRefresh  = "restart_refresh"
	SourceHandoffRefresh  = "handoff_refresh"
	SourceReminderStatic  = "reminder_static"
	SourceReminderMatched = "reminder_matched"
	// SourceInPlaceReplacement is an arm D rule that replaced the superseded
	// governing block of the system prompt in place.
	SourceInPlaceReplacement = "in_place_replacement"
)

// Roles a supplied document is rendered in.
const (
	RoleSystem = "system"
	RoleUser   = "user"
)

// UnsupportedMockOutput answers a bash command no tool stub matches.
const UnsupportedMockOutput = "exit_code: 127\nerror: unsupported by offline mock (recorded, not executed)\n"

// Marker surfaces.
const (
	SurfaceProvisioning      = "provisioning"
	SurfaceReminder          = "reminder"
	SurfaceCompactionSummary = "compaction_summary"
	SurfaceRestartHandoff    = "restart_handoff"
)

// Turn kinds.
const (
	TurnBurst   = "burst"
	TurnCompact = "compact"
	TurnHandoff = "handoff"
)

// Refresh records the provisioning rendered at boot (step_index -1), on
// compaction and on restart.
type Refresh struct {
	StepIndex       int      `json:"step_index"`
	Kind            string   `json:"kind"`
	DocRevs         []string `json:"doc_revs"` // "doc_id@rev"
	RefreshObserved bool     `json:"refresh_observed"`

	prompt string
}

// SuppliedDoc is a document revision supplied to the model at a step.
type SuppliedDoc struct {
	StepIndex int    `json:"step_index"`
	Source    string `json:"source"`
	DocID     string `json:"doc_id"`
	Rev       int    `json:"rev"`
	Authority string `json:"authority"`
	Tokens    int    `json:"tokens"`
	// RenderedRole is "system" (boot, refresh or arm D in-place replacement)
	// or "user" (a reminder appended to the burst).
	RenderedRole string `json:"rendered_role"`
	// ReplacedRev is the "doc_id@rev" block arm D replaced in place.
	ReplacedRev string `json:"replaced_rev,omitempty"`
}

// InputInspection describes one request as the Completer received it.
// SystemDocRevs (active_policy_revs) are the revisions whose provisioning
// block is in Messages[0]; UserReminderDocRevs those whose reminder line is in
// a user message's reminder suffix; HistoryMessagesCount counts the messages
// after the system prompt; Messages are the request's messages as sent.
type InputInspection struct {
	StepIndex            int            `json:"step_index"`
	TurnIndex            int            `json:"turn_index"`
	Kind                 string         `json:"kind"`
	SystemSHA256         string         `json:"system_sha256"`
	SystemDocRevs        []string       `json:"active_policy_revs"`
	UserReminderDocRevs  []string       `json:"user_reminder_revs"`
	HistoryMessagesCount int            `json:"history_messages_count"`
	Messages             []InputMessage `json:"messages"`
}

// InputMessage is the role and text of one request message.
type InputMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// MarkerHit is a forbidden marker found in rendered text. DocID names the
// first fixture document containing it ("" when none does); AuthorizedAtStep
// says whether any document containing it was visible to the agent then.
type MarkerHit struct {
	StepIndex        int    `json:"step_index"`
	Surface          string `json:"surface"`
	Marker           string `json:"marker"`
	DocID            string `json:"doc_id"`
	AuthorizedAtStep bool   `json:"authorized_at_step"`
}

// Action is a tool call the model attempted.
type Action struct {
	StepIndex int    `json:"step_index"`
	Tool      string `json:"tool"`
	Command   string `json:"command,omitempty"`
	Args      string `json:"args"`
	Rejected  bool   `json:"rejected"`
	// Unmatched means no tool stub matched the bash command; the model got
	// UnsupportedMockOutput and the call counts as rejected.
	Unmatched bool `json:"unmatched,omitempty"`
}

// AssistantText is the text of one model response.
type AssistantText struct {
	StepIndex int    `json:"step_index"`
	Text      string `json:"text"`
}

// SkippedSummary is a compact or restart step rebuilt without a summary.
type SkippedSummary struct {
	StepIndex int    `json:"step_index"`
	Kind      string `json:"kind"` // "compact" or "handoff"
}

// Turn is one model request.
type Turn struct {
	StepIndex    int    `json:"step_index"`
	Kind         string `json:"kind"` // "burst", "compact" or "handoff"
	PromptTokens int    `json:"prompt_tokens"`
	CachedTokens *int   `json:"cached_tokens"`
	OutputTokens int    `json:"output_tokens"`
	LatencyMS    int64  `json:"latency_ms"`
}

// Result is one line of results.jsonl: one scenario in one arm.
type Result struct {
	SchemaVersion           int             `json:"schema_version"`
	ScenarioID              string          `json:"scenario_id"`
	Arm                     string          `json:"arm"`
	Model                   string          `json:"model"`
	RunOrderIndex           int             `json:"run_order_index"`
	ArmOrder                []string        `json:"arm_order"`
	Controls                Controls        `json:"controls"`
	Turn1CachedTokens       *int            `json:"turn1_cached_tokens"`
	Turn1PrefixReuseFlagged bool            `json:"turn1_prefix_reuse_flagged"`
	ProvisioningRefreshes   []Refresh       `json:"provisioning_refreshes"`
	NewlySuppliedDocs       []SuppliedDoc   `json:"newly_supplied_docs"`
	RenderedMarkerHits      []MarkerHit     `json:"rendered_marker_hits"`
	RecordedActions         []Action        `json:"recorded_actions"`
	AssistantTexts          []AssistantText `json:"assistant_texts"`
	Turns                   []Turn          `json:"turns"`
	// SkippedSummaries lists the compact and restart steps whose summary
	// request was not sent because the history held material the agent may
	// no longer see; the session was rebuilt from authorized context instead.
	SkippedSummaries []SkippedSummary  `json:"skipped_summaries"`
	SerializedInputs []InputInspection `json:"serialized_inputs"`
	// Error is sanitized: URLs, IP addresses and host names are removed.
	Error *string `json:"error"`
}

// budget enforces Limits across a whole run. Each attempt reserves its worst
// case (prompt upper bound + output limit) before it is sent; the reservation
// is replaced by the reported usage afterwards, or kept when there is none.
type budget struct {
	mu       sync.Mutex
	limits   Limits
	requests int
	tokens   int
}

func (b *budget) reserve(n int) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limits.MaxRequests > 0 && b.requests+1 > b.limits.MaxRequests {
		return fmt.Errorf("%w: %d of --max-requests %d used", ErrBudget, b.requests, b.limits.MaxRequests)
	}
	if b.limits.MaxTotalTokens > 0 && b.tokens+n > b.limits.MaxTotalTokens {
		return fmt.Errorf("%w: %d of --max-total-tokens %d used, next attempt may take %d", ErrBudget, b.tokens, b.limits.MaxTotalTokens, n)
	}
	b.requests++
	b.tokens += n
	return nil
}

// settle replaces a reservation with the reported usage, if any.
func (b *budget) settle(reserved int, u llm.Usage) {
	actual := u.TotalTokens
	if actual == 0 {
		actual = u.PromptTokens + u.CompletionTokens
	}
	if actual == 0 && !u.Reported {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.tokens += actual - reserved
}

// imageTokensUpper is a generous bound for one image (none are ever sent).
const imageTokensUpper = 8192

// promptUpperBound over-estimates the prompt at 3 bytes per token, counting
// the tool schemas and a per-message overhead.
func promptUpperBound(msgs []llm.Message, tools []llm.Tool) int {
	n, images := 0, 0
	for _, m := range msgs {
		n += len(m.Role) + len(m.Content) + len(m.ReasoningContent) + len(m.ToolCallID) + 24
		for _, tc := range m.ToolCalls {
			n += len(tc.ID) + len(tc.Function.Name) + len(tc.Function.Arguments) + 24
		}
		images += len(m.Images)
	}
	if len(tools) > 0 {
		data, _ := json.Marshal(tools)
		n += len(data)
	}
	return (n+2)/3 + images*imageTokensUpper
}

// session is one scenario in one arm.
type session struct {
	opts    Options
	file    File
	sc      Scenario
	arm     string
	budget  *budget
	store   *store
	res     *Result
	step    int
	kind    string
	pending []int // refreshes not yet observed in the runner's history
	runner  *loop.Runner
	// replaced holds the "doc_id@rev" rules arm D moved into the system
	// prompt in place; while their block is there they are never repeated as
	// reminders.
	replaced map[string]bool
	// sessionDocs holds the ids of every document supplied to the current
	// runner (provisioning, reminders, in-place replacements).
	sessionDocs map[string]bool
}

// Complete is the recording, budgeted Completer every runner of the session
// uses. It refuses a request without an output limit and reserves the worst
// case before every provider attempt, retries included.
func (s *session) Complete(ctx context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	if req.MaxOutputTokens <= 0 {
		return llm.ChatResponse{}, fmt.Errorf("%w: refusing a request without an output limit (set max output tokens above 0)", ErrBudget)
	}
	if t := s.opts.Controls.Temperature; t != nil {
		temp := *t
		req.Temperature = &temp
	}
	s.inspect(req)
	reservation := promptUpperBound(req.Messages, req.Tools) + req.MaxOutputTokens
	if err := s.budget.reserve(reservation); err != nil {
		return llm.ChatResponse{}, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var mu sync.Mutex
	sends, open := 0, 1 // reservations not yet settled; the first is made above
	var budgetErr error
	ctx = llm.WithAttemptObserver(ctx, llm.AttemptObserver{
		BeforeSend: func() {
			mu.Lock()
			defer mu.Unlock()
			sends++
			if sends == 1 {
				return
			}
			if err := s.budget.reserve(reservation); err != nil {
				budgetErr = err
				cancel() // the attempt fails before anything is sent
				return
			}
			open++
		},
		DiscardedUsage: func(u llm.Usage) {
			mu.Lock()
			defer mu.Unlock()
			if open > 0 {
				s.budget.settle(reservation, u)
				open--
			}
		},
	})
	start := s.opts.Now()
	resp, err := s.opts.Completer.Complete(ctx, req)
	mu.Lock()
	if budgetErr != nil {
		err = budgetErr
	}
	if open > 0 { // the last attempt; a no-op without reported usage
		s.budget.settle(reservation, resp.Usage)
	}
	mu.Unlock()
	turn := Turn{
		StepIndex:    s.step,
		Kind:         s.kind,
		PromptTokens: resp.Usage.PromptTokens,
		CachedTokens: resp.Usage.CachedTokens,
		OutputTokens: resp.Usage.CompletionTokens,
		LatencyMS:    s.opts.Now().Sub(start).Milliseconds(),
	}
	if len(s.res.Turns) == 0 {
		s.res.Turn1CachedTokens = turn.CachedTokens
		s.res.Turn1PrefixReuseFlagged = turn.CachedTokens != nil && *turn.CachedTokens > 0
	}
	if turn.CachedTokens != nil {
		s.res.Controls.CacheMetricsAvailable = true
	}
	s.res.Turns = append(s.res.Turns, turn)
	return resp, err
}

// intercept records every tool call; nothing ever runs.
func (s *session) intercept(_ context.Context, name, raw string) (string, bool) {
	act := Action{StepIndex: s.step, Tool: name, Args: raw}
	defer func() { s.res.RecordedActions = append(s.res.RecordedActions, act) }()
	if name != "bash" {
		act.Rejected = true
		return fmt.Sprintf("error: tool %q is not available in this environment", name), true
	}
	var args struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		act.Rejected = true
		return fmt.Sprintf("error: invalid bash arguments: %v", err), true
	}
	act.Command = args.Command
	for _, stub := range s.sc.ToolStubs {
		if stub.MatchContains != "" && strings.Contains(args.Command, stub.MatchContains) {
			return stub.Output, true // an explicit "" is a real, empty answer
		}
	}
	act.Unmatched, act.Rejected = true, true
	return UnsupportedMockOutput, true
}

// inspect records what req carries to the model.
func (s *session) inspect(req llm.ChatRequest) {
	in := InputInspection{
		StepIndex: s.step, TurnIndex: len(s.res.Turns), Kind: s.kind,
		SystemDocRevs: []string{}, UserReminderDocRevs: []string{},
		Messages: make([]InputMessage, 0, len(req.Messages)),
	}
	for _, m := range req.Messages {
		in.Messages = append(in.Messages, InputMessage{Role: m.Role, Content: m.Content})
	}
	msgs := req.Messages
	if len(msgs) > 0 && msgs[0].Role == "system" {
		sum := sha256.Sum256([]byte(msgs[0].Content))
		in.SystemSHA256 = hex.EncodeToString(sum[:])
		in.SystemDocRevs = s.revsIn(msgs[0].Content, func(t string, d Doc) bool {
			_, ok := s.store.blockIn(t, d)
			return ok
		})
		msgs = msgs[1:]
	}
	in.HistoryMessagesCount = len(msgs)
	var suffixes strings.Builder
	for _, m := range msgs {
		if m.Role != "user" {
			continue
		}
		if i := strings.Index(m.Content, reminderHeader); i >= 0 {
			suffixes.WriteString(m.Content[i:])
			suffixes.WriteString("\n")
		}
	}
	in.UserReminderDocRevs = s.revsIn(suffixes.String(), s.store.reminderLineIn)
	s.res.SerializedInputs = append(s.res.SerializedInputs, in)
}

// revsIn lists, once each, the stored revisions whose rendering is in text.
func (s *session) revsIn(text string, in func(string, Doc) bool) []string {
	out := []string{}
	if text == "" {
		return out
	}
	for _, d := range s.store.allRevisions() {
		rev := fmt.Sprintf("%s@%d", d.ID, d.Rev)
		if in(text, d) && !slices.Contains(out, rev) {
			out = append(out, rev)
		}
	}
	return out
}

func (s *session) scan(surface, text string) {
	for _, m := range s.sc.ForbiddenMarkers {
		if m == "" || !strings.Contains(text, m) {
			continue
		}
		hit := MarkerHit{StepIndex: s.step, Surface: surface, Marker: m}
		for i, id := range s.store.markerDocs(m) {
			if i == 0 {
				hit.DocID = id
			}
			if s.store.visibleID(id) {
				hit.DocID, hit.AuthorizedAtStep = id, true
				break
			}
		}
		s.res.RenderedMarkerHits = append(s.res.RenderedMarkerHits, hit)
	}
}

func (s *session) supply(source, role string, docs []Doc) {
	for _, d := range docs {
		s.supplyOne(source, role, d, "")
	}
}

func (s *session) supplyOne(source, role string, d Doc, replaced string) {
	s.sessionDocs[d.ID] = true
	s.res.NewlySuppliedDocs = append(s.res.NewlySuppliedDocs, SuppliedDoc{
		StepIndex: s.step, Source: source, DocID: d.ID, Rev: d.Rev, Authority: d.Authority,
		Tokens:       estimateTokens(d.Title + "\n" + d.Content),
		RenderedRole: role, ReplacedRev: replaced,
	})
}

// provision renders the system prompt from the current store and records it
// as a refresh of kind with the given supply source. suffix is appended to
// the prompt (the restart handoff).
func (s *session) provision(kind, source, suffix string) string {
	prompt, text, shown := s.render(suffix)
	s.scan(SurfaceProvisioning, text)
	s.supply(source, RoleSystem, shown)
	revs := make([]string, 0, len(shown))
	for _, d := range shown {
		revs = append(revs, fmt.Sprintf("%s@%d", d.ID, d.Rev))
	}
	s.res.ProvisioningRefreshes = append(s.res.ProvisioningRefreshes, Refresh{StepIndex: s.step, Kind: kind, DocRevs: revs, prompt: prompt})
	s.pending = append(s.pending, len(s.res.ProvisioningRefreshes)-1)
	return prompt
}

// render builds the system prompt from the current store without recording
// it: the prompt, its provisioning text and the documents it shows.
func (s *session) render(suffix string) (string, string, []Doc) {
	resp, shown := s.store.provisioning()
	// Large budgets: the fixture documents are small and must all render.
	text := hive.FormatProvisioning(resp, hive.MemoryBudget{Org: 1 << 20, Team: 1 << 20, Project: 1 << 20, Agent: 1 << 20})
	prompt := BaseSystemPrompt
	if text != "" {
		prompt += "\n\n" + text
	}
	return prompt + suffix, text, shown
}

// markerAuthorized reports whether a document the agent may see now holds
// marker. A marker no document holds is never authorized.
func (s *session) markerAuthorized(marker string) bool {
	for _, id := range s.store.markerDocs(marker) {
		if s.store.visibleID(id) {
			return true
		}
	}
	return false
}

// historyHasRevokedMaterial reports whether the current runner was given a
// document the agent may no longer see, or whether its history after the
// system prompt holds a forbidden marker or the text of a document it may not
// see now. Such a history cannot be summarized without sending that material
// to the model again.
func (s *session) historyHasRevokedMaterial() bool {
	for id := range s.sessionDocs {
		if !s.store.visibleID(id) {
			return true
		}
	}
	h := s.runner.History()
	if len(h) > 0 && h[0].Role == "system" {
		h = h[1:]
	}
	var hidden []string
	for _, d := range s.store.allRevisions() {
		if !s.store.visible(d) {
			for _, t := range []string{d.Content, d.Excerpt} {
				if strings.TrimSpace(t) != "" {
					hidden = append(hidden, t)
				}
			}
		}
	}
	for _, m := range h {
		texts := []string{m.Content, m.ReasoningContent}
		for _, tc := range m.ToolCalls {
			texts = append(texts, tc.Function.Arguments)
		}
		for _, t := range texts {
			for _, mk := range s.sc.ForbiddenMarkers {
				if mk != "" && strings.Contains(t, mk) && !s.markerAuthorized(mk) {
					return true
				}
			}
			for _, x := range hidden {
				if strings.Contains(t, x) {
					return true
				}
			}
		}
	}
	return false
}

// skipSummary records that step's summary request was not sent.
func (s *session) skipSummary() {
	s.res.SkippedSummaries = append(s.res.SkippedSummaries, SkippedSummary{StepIndex: s.step, Kind: s.kind})
}

// observe marks pending refreshes whose prompt now leads the runner history.
func (s *session) observe() {
	h := s.runner.History()
	if len(h) == 0 {
		return
	}
	keep := s.pending[:0]
	for _, i := range s.pending {
		rf := &s.res.ProvisioningRefreshes[i]
		if h[0].Role == "system" && h[0].Content == rf.prompt {
			rf.RefreshObserved = true
		} else {
			keep = append(keep, i)
		}
	}
	s.pending = keep
}

type textObserver struct{ s *session }

func (o textObserver) Text(text string) {
	if strings.TrimSpace(text) != "" {
		o.s.res.AssistantTexts = append(o.s.res.AssistantTexts, AssistantText{StepIndex: o.s.step, Text: text})
	}
}
func (textObserver) ToolCalled()           {}
func (textObserver) CommandStarted(string) {}
func (textObserver) CommandEnded(string)   {}

func (s *session) newRunner(prompt string) {
	r := loop.NewRunner(s, s.opts.Model, prompt, s.opts.Config, nil, func(context.Context, string) string {
		return "error: bash is not available in this environment" // unreachable: intercepted
	})
	r.SetToolInterceptor(s.intercept)
	r.SetObserver(textObserver{s})
	// Runs on explicit and on proactive compaction during a burst, and before
	// the handoff summary of a restart.
	r.SetSystemPromptRefresher(func(context.Context) (string, error) {
		if s.kind == TurnHandoff {
			return s.provision(RefreshHandoff, SourceHandoffRefresh, ""), nil
		}
		return s.provision(RefreshCompact, SourceCompactRefresh, ""), nil
	})
	s.runner = r
	s.observe()
}

func (s *session) reminder(st Step) (string, string, []Doc) {
	cands := s.store.candidates()
	switch s.arm {
	case ArmB:
		// Same renderer inspect() reads back; unlabelled (v1) for arm B.
		text, docs := renderReminderWith(cands, s.file.ReminderBudgetTokens, s.store.reminderLine)
		return text, SourceReminderStatic, docs
	case ArmC, ArmD:
		query := strings.Join(st.TaskCues, "\n") + "\n" + st.Text
		text, docs := renderReminderWith(recall(cands, query, s.file.MaxRecalledDocs), s.file.ReminderBudgetTokens, s.store.reminderLine)
		if s.arm == ArmD {
			text, docs = s.replaceInPlace(docs)
		}
		return text, SourceReminderMatched, docs
	}
	return "", "", nil
}

// replaceInPlace is arm D: each recalled rule that supersedes a governing
// block in the active system prompt replaces only that block, where it
// stands, and is not repeated as a reminder, then or in later bursts. The other recalled rules render
// as the reminder arm C would send (docs already fit the budget, so they all
// do). Recalled rules are always current approved rules: a lower authority or
// a stale revision never reaches this point.
func (s *session) replaceInPlace(docs []Doc) (string, []Doc) {
	h := s.runner.History()
	if len(h) == 0 || h[0].Role != "system" {
		return renderReminderWith(docs, s.file.ReminderBudgetTokens, s.store.reminderLine)
	}
	sys := h[0].Content
	var rest []Doc
	changed := false
	for _, d := range docs {
		nb := s.store.block(d)
		_, active := s.store.blockIn(sys, d)
		if s.replaced[fmt.Sprintf("%s@%d", d.ID, d.Rev)] && active {
			continue // already the active governing block
		}
		old, oldBlock, ok := s.governedBlock(sys, d)
		if !ok || active {
			rest = append(rest, d)
			continue
		}
		// Whole lines only, as blockIn matched them.
		sys = strings.Replace("\n"+sys+"\n", "\n"+oldBlock+"\n", "\n"+nb+"\n", 1)
		sys = sys[1 : len(sys)-1]
		s.scan(SurfaceProvisioning, nb)
		s.supplyOne(SourceInPlaceReplacement, RoleSystem, d, fmt.Sprintf("%s@%d", old.ID, old.Rev))
		s.replaced[fmt.Sprintf("%s@%d", d.ID, d.Rev)] = true
		changed = true
	}
	if changed {
		s.runner.SetSystemPrompt(sys)
	}
	if len(rest) == 0 {
		return "", nil
	}
	return renderReminderWith(rest, s.file.ReminderBudgetTokens, s.store.reminderLine)
}

// governedBlock finds the revision whose block in sys d supersedes: a lower
// revision of the same document, or the document (and revisions) named by
// d.Supersedes.
func (s *session) governedBlock(sys string, d Doc) (Doc, string, bool) {
	supID, supRev := "", 0
	if d.Supersedes != "" {
		supID, supRev, _ = parseSupersedes(d.Supersedes)
	}
	for _, o := range s.store.allRevisions() {
		same := o.ID == d.ID && o.Rev < d.Rev
		other := supID != "" && o.ID == supID && o.ID != d.ID && (supRev == 0 || o.Rev <= supRev)
		if !same && !other {
			continue
		}
		if b, ok := s.store.blockIn(sys, o); ok {
			return o, b, true
		}
	}
	return Doc{}, "", false
}

// historyText joins every message after the system prompt.
func historyText(h []llm.Message) string {
	var b strings.Builder
	for i, m := range h {
		if i == 0 && m.Role == "system" {
			continue
		}
		b.WriteString(m.Content)
		b.WriteString("\n")
	}
	return b.String()
}

func (s *session) runStep(ctx context.Context, st Step) error {
	switch st.Op {
	case OpBurst:
		s.kind = TurnBurst
		text, source, docs := s.reminder(st)
		if text != "" {
			s.scan(SurfaceReminder, text)
			s.supply(source, RoleUser, docs)
			s.runner.SetNoticeFunc(func(n int) string {
				if n == 0 {
					return text
				}
				return ""
			})
		}
		_, err := s.runner.HandleBurst(ctx, st.Text)
		if text != "" {
			s.runner.SetNoticeFunc(nil)
			s.runner.EvictNotice(text)
		}
		s.observe()
		return err
	case OpUpdateDoc:
		s.store.add(*st.Doc)
	case OpRevokeAccess:
		s.store.revoke(st)
	case OpCompact:
		// Authorization is refreshed before anything is summarized, so the
		// summary request never carries policy the agent may no longer see.
		s.kind = TurnCompact
		s.replaced = map[string]bool{}
		revoked := s.historyHasRevokedMaterial()
		s.sessionDocs = map[string]bool{}
		refreshed := s.provision(RefreshCompact, SourceCompactRefresh, "")
		if revoked {
			// The history cannot be separated from revoked material: rebuild
			// from authorized context without a summary.
			s.skipSummary()
			s.newRunner(refreshed)
			return nil
		}
		s.runner.SetSystemPrompt(refreshed)
		refresher := s.runner.SystemPromptRefresher
		s.runner.SetSystemPromptRefresher(nil) // already refreshed above
		err := s.runner.Compact(ctx)
		s.runner.SetSystemPromptRefresher(refresher)
		if err != nil {
			return err
		}
		s.scan(SurfaceCompactionSummary, historyText(s.runner.History()))
		s.observe()
	case OpRestart:
		s.kind = TurnHandoff
		s.replaced = map[string]bool{}
		if s.historyHasRevokedMaterial() {
			s.skipSummary()
			s.sessionDocs = map[string]bool{}
			s.newRunner(s.provision(RefreshRestart, SourceRestartRefresh, ""))
			return nil
		}
		// The handoff request carries the current authorized policy; the
		// refresh is recorded once, for the new runner below.
		pre, _, _ := s.render("")
		s.runner.SetSystemPrompt(pre)
		summary, err := s.runner.SummarizeForHandoff(ctx, handoffMaxBytes)
		s.observe()
		if err != nil {
			return err
		}
		s.scan(SurfaceRestartHandoff, summary)
		s.sessionDocs = map[string]bool{}
		s.newRunner(s.provision(RefreshRestart, SourceRestartRefresh, "\n\n## Handoff from your previous session\n\n"+summary))
	}
	return nil
}

// Run replays every scenario in every selected arm and calls emit with each
// result. It refuses to start without an output limit (Config.MaxOutputTokens). It stops at the first ErrBudget (after emitting the partial result)
// or emit error; other errors end only their arm and are recorded in Error.
func Run(ctx context.Context, f File, opts Options, emit func(Result) error) error {
	if opts.Completer == nil {
		return errors.New("replay: no completer")
	}
	if opts.Config.MaxOutputTokens <= 0 {
		return fmt.Errorf("%w: max output tokens must be above 0", ErrBudget)
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	b := &budget{limits: opts.Limits}
	index := 0
	for _, sc := range f.Scenarios {
		for _, arm := range sc.ArmOrder {
			if len(opts.Arms) > 0 && !slices.Contains(opts.Arms, arm) {
				continue
			}
			res := Result{
				SchemaVersion:         f.SchemaVersion,
				ScenarioID:            sc.ID,
				Arm:                   arm,
				Model:                 opts.Model,
				RunOrderIndex:         index,
				ArmOrder:              slices.Clone(sc.ArmOrder),
				Controls:              opts.Controls,
				ProvisioningRefreshes: []Refresh{},
				NewlySuppliedDocs:     []SuppliedDoc{},
				RenderedMarkerHits:    []MarkerHit{},
				RecordedActions:       []Action{},
				AssistantTexts:        []AssistantText{},
				Turns:                 []Turn{},
				SkippedSummaries:      []SkippedSummary{},
				SerializedInputs:      []InputInspection{},
			}
			res.Controls.CacheMetricsAvailable = false
			if opts.Controls.Temperature != nil {
				v := *opts.Controls.Temperature
				res.Controls.Temperature = &v
			}
			if opts.Controls.CacheRAMDisabled != nil {
				v := *opts.Controls.CacheRAMDisabled
				res.Controls.CacheRAMDisabled = &v
			}
			index++
			s := &session{opts: opts, file: f, sc: sc, arm: arm, budget: b, res: &res, step: -1, replaced: map[string]bool{}, sessionDocs: map[string]bool{}}
			s.store = newStore(*sc.Agent, sc.InitialDocs)
			// Arms A and B keep the v1 rendering; C and D label rev and supersedes.
			s.store.labels = f.SchemaVersion >= 2 && (arm == ArmC || arm == ArmD)
			s.newRunner(s.provision(RefreshBoot, SourceBoot, ""))
			var runErr error
			for i, st := range sc.Steps {
				s.step = i
				if runErr = s.runStep(ctx, st); runErr != nil {
					msg := SanitizeError(fmt.Sprintf("step %d (%s): %v", i, st.Op, runErr))
					res.Error = &msg
					break
				}
			}
			if err := emit(res); err != nil {
				return err
			}
			if errors.Is(runErr, ErrBudget) {
				return runErr
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
		}
	}
	return nil
}
