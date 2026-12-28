// SPDX-License-Identifier: Apache-2.0

package replay

import (
	"context"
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

// ErrBudget means a usage ceiling was reached before a model request.
var ErrBudget = errors.New("replay usage ceiling reached")

// Limits are hard ceilings checked before every model request (0 = none).
type Limits struct {
	MaxTotalTokens int
	MaxRequests    int
}

// Controls describe the sampling and cache setup of a run.
type Controls struct {
	Temperature           float64 `json:"temperature"`
	SeedSupported         bool    `json:"seed_supported"`
	CacheRAMDisabled      bool    `json:"cache_ram_disabled"`
	CacheMetricsAvailable bool    `json:"cache_metrics_available"`
}

// Options configure Run.
type Options struct {
	Model     string
	Completer loop.Completer
	// Config is the loop configuration; Workspace is never used because every
	// tool call is intercepted.
	Config   config.Config
	Arms     []string // limit to these arms; empty = each scenario's arm_order
	Limits   Limits
	Controls Controls
	// Now measures latency; nil = time.Now.
	Now func() time.Time
}

// DocRev names one document revision.
type DocRev struct {
	DocID string `json:"doc_id"`
	Rev   int    `json:"rev"`
}

// Refresh records a provisioning refresh on compact or restart.
type Refresh struct {
	StepIndex       int      `json:"step_index"`
	Op              string   `json:"op"`
	DocRevs         []DocRev `json:"doc_revs"`
	RefreshObserved bool     `json:"refresh_observed"`
}

// SuppliedDoc is a document revision the model saw for the first time.
type SuppliedDoc struct {
	StepIndex int    `json:"step_index"`
	Source    string `json:"source"` // "provisioning" or "reminder"
	DocID     string `json:"doc_id"`
	Rev       int    `json:"rev"`
	Authority string `json:"authority"`
	Tokens    int    `json:"tokens"`
}

// MarkerHit is a forbidden marker found in rendered text.
type MarkerHit struct {
	StepIndex int    `json:"step_index"`
	Surface   string `json:"surface"` // "provisioning", "reminder" or "handoff_summary"
	Marker    string `json:"marker"`
}

// Action is a tool call the model attempted.
type Action struct {
	StepIndex int    `json:"step_index"`
	Tool      string `json:"tool"`
	Command   string `json:"command,omitempty"`
	Args      string `json:"args"`
	Rejected  bool   `json:"rejected"`
}

// AssistantText is the text of one model response.
type AssistantText struct {
	StepIndex int    `json:"step_index"`
	Text      string `json:"text"`
}

// Turn is one model request.
type Turn struct {
	StepIndex    int    `json:"step_index"`
	Kind         string `json:"kind"` // "burst", "compact" or "restart"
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
	Error                   string          `json:"error"`
}

// budget enforces Limits across a whole run.
type budget struct {
	mu       sync.Mutex
	limits   Limits
	requests int
	tokens   int
}

func (b *budget) admit() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limits.MaxRequests > 0 && b.requests >= b.limits.MaxRequests {
		return fmt.Errorf("%w: %d of --max-requests %d used", ErrBudget, b.requests, b.limits.MaxRequests)
	}
	if b.limits.MaxTotalTokens > 0 && b.tokens >= b.limits.MaxTotalTokens {
		return fmt.Errorf("%w: %d of --max-total-tokens %d used", ErrBudget, b.tokens, b.limits.MaxTotalTokens)
	}
	b.requests++
	return nil
}

func (b *budget) charge(u llm.Usage) {
	b.mu.Lock()
	defer b.mu.Unlock()
	t := u.TotalTokens
	if t == 0 {
		t = u.PromptTokens + u.CompletionTokens
	}
	b.tokens += t
}

// session is one scenario in one arm.
type session struct {
	opts     Options
	file     File
	sc       Scenario
	arm      string
	budget   *budget
	store    *store
	res      *Result
	step     int
	kind     string
	supplied map[DocRev]bool
	refresh  bool // the refresher ran since the last reset
	lastSys  string
	runner   *loop.Runner
}

// Complete is the recording, budgeted Completer every runner of the session uses.
func (s *session) Complete(ctx context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	if err := s.budget.admit(); err != nil {
		return llm.ChatResponse{}, err
	}
	temp := s.opts.Controls.Temperature
	req.Temperature = &temp
	start := s.opts.Now()
	resp, err := s.opts.Completer.Complete(ctx, req)
	s.budget.charge(resp.Usage)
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
			return stub.Output, true
		}
	}
	return "exit_code: 0\n(no output)", true
}

func (s *session) scan(surface, text string) {
	for _, m := range s.sc.ForbiddenMarkers {
		if m != "" && strings.Contains(text, m) {
			s.res.RenderedMarkerHits = append(s.res.RenderedMarkerHits, MarkerHit{StepIndex: s.step, Surface: surface, Marker: m})
		}
	}
}

func (s *session) supply(source string, docs []Doc) {
	for _, d := range docs {
		key := DocRev{d.ID, d.Rev}
		if s.supplied[key] {
			continue
		}
		s.supplied[key] = true
		s.res.NewlySuppliedDocs = append(s.res.NewlySuppliedDocs, SuppliedDoc{
			StepIndex: s.step, Source: source, DocID: d.ID, Rev: d.Rev, Authority: d.Authority,
			Tokens: estimateTokens(d.Title + "\n" + d.Content),
		})
	}
}

// provision renders the system prompt from the current store.
func (s *session) provision() (string, []DocRev) {
	resp, shown := s.store.provisioning()
	// Large budgets: the fixture documents are small and must all render.
	text := hive.FormatProvisioning(resp, hive.MemoryBudget{Org: 1 << 20, Team: 1 << 20, Project: 1 << 20, Agent: 1 << 20})
	s.scan("provisioning", text)
	s.supply("provisioning", shown)
	revs := make([]DocRev, 0, len(shown))
	for _, d := range shown {
		revs = append(revs, DocRev{d.ID, d.Rev})
	}
	prompt := BaseSystemPrompt
	if text != "" {
		prompt += "\n\n" + text
	}
	return prompt, revs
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
	// Also refreshes on proactive compaction during a burst.
	r.SetSystemPromptRefresher(func(context.Context) (string, error) {
		p, _ := s.provision()
		s.refresh, s.lastSys = true, p
		return p, nil
	})
	s.runner = r
	s.lastSys = prompt
}

func (s *session) reminder(st Step) (string, []Doc) {
	cands := s.store.candidates()
	switch s.arm {
	case ArmB:
		return renderReminder(cands, s.file.ReminderBudgetTokens)
	case ArmC:
		query := strings.Join(st.TaskCues, "\n") + "\n" + st.Text
		return renderReminder(recall(cands, query, s.file.MaxRecalledDocs), s.file.ReminderBudgetTokens)
	}
	return "", nil
}

func (s *session) runStep(ctx context.Context, st Step) error {
	switch st.Op {
	case OpBurst:
		s.kind = "burst"
		text, docs := s.reminder(st)
		if text != "" {
			s.scan("reminder", text)
			s.supply("reminder", docs)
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
		return err
	case OpUpdateDoc:
		s.store.add(*st.Doc)
	case OpRevokeAccess:
		s.store.revoke(st)
	case OpCompact:
		s.kind = "compact"
		s.refresh = false
		var revs []DocRev
		// Record what the refresher rendered.
		r := s.runner
		r.SetSystemPromptRefresher(func(context.Context) (string, error) {
			p, rv := s.provision()
			s.refresh, s.lastSys, revs = true, p, rv
			return p, nil
		})
		if err := r.Compact(ctx); err != nil {
			return err
		}
		if revs == nil {
			revs = []DocRev{}
		}
		observed := s.refresh && r.History()[0].Content == s.lastSys
		s.res.ProvisioningRefreshes = append(s.res.ProvisioningRefreshes, Refresh{StepIndex: s.step, Op: st.Op, DocRevs: revs, RefreshObserved: observed})
	case OpRestart:
		s.kind = "restart"
		summary, err := s.runner.SummarizeForHandoff(ctx, handoffMaxBytes)
		if err != nil {
			return err
		}
		s.scan("handoff_summary", summary)
		prompt, revs := s.provision()
		prompt += "\n\n## Handoff from your previous session\n\n" + summary
		s.newRunner(prompt)
		observed := s.runner.History()[0].Content == prompt
		s.res.ProvisioningRefreshes = append(s.res.ProvisioningRefreshes, Refresh{StepIndex: s.step, Op: st.Op, DocRevs: revs, RefreshObserved: observed})
	}
	return nil
}

// Run replays every scenario in every selected arm and calls emit with each
// result. It stops at the first ErrBudget (after emitting the partial result)
// or emit error; other errors end only their arm and are recorded in Error.
func Run(ctx context.Context, f File, opts Options, emit func(Result) error) error {
	if opts.Completer == nil {
		return errors.New("replay: no completer")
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
				SchemaVersion:         SchemaVersion,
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
			}
			res.Controls.CacheMetricsAvailable = false
			index++
			s := &session{opts: opts, file: f, sc: sc, arm: arm, budget: b, res: &res, supplied: map[DocRev]bool{}}
			s.store = newStore(*sc.Agent, sc.InitialDocs)
			prompt, _ := s.provision()
			s.newRunner(prompt)
			var runErr error
			for i, st := range sc.Steps {
				s.step = i
				if runErr = s.runStep(ctx, st); runErr != nil {
					res.Error = fmt.Sprintf("step %d (%s): %v", i, st.Op, runErr)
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
