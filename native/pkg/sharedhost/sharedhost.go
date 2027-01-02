// SPDX-License-Identifier: Apache-2.0

// Package sharedhost runs many agents, also of different Forts, in one process
// that has no shell. It is the public face of Adjutant's shared-host runtime:
//
//   - A Host wakes the session of an agent when an Event is delivered, and
//     evicts it from memory when it was idle for Session.SleepAfter.
//   - A session has the tools of its ToolRegistry and no others. There is no
//     bash, view_image or other local file tool to switch on: no configuration,
//     prompt or reload adds one. RegisterCombineTools and RegisterComputeTool
//     add the tools that come with this package.
//   - Before a turn and before its tool calls, the session's
//     AuthorizationRefresher must confirm the authorization; without that
//     nothing is sent and no tool runs. A revocation discards the conversation
//     and the handoff note. Authorization.Tools replaces the tools of the
//     running session. Call Host.InvalidateAuthorization when something
//     changed, so that this happens at the next tool call.
//   - A SharkfinWatcher delivers the messages of each agent.
//   - A Gate pauses the agents it is given to, usually those of one Fort.
//
// # Local disk
//
// Nothing here writes to a disk unless it is given one of the stores made by
// NewFilePendingStore, NewFileHandoffStore, NewFileCursorStore or
// NewFileGateStore. These are for a self-hosted process on a single host and
// must not be used in a stateless (Cloud) deployment. The Mem stores are free
// of disk access, but a restart loses what they hold: a stateless deployment
// that must keep it implements PendingStore, HandoffStore and CursorStore on a
// database.
package sharedhost

import (
	"github.com/Work-Fort/Adjutant/native/internal/combineread"
	"github.com/Work-Fort/Adjutant/native/internal/completer"
	"github.com/Work-Fort/Adjutant/native/internal/computesubmit"
	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/hold"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
	"github.com/Work-Fort/Adjutant/native/internal/loop"
	"github.com/Work-Fort/Adjutant/native/internal/sharedhost"
	"github.com/Work-Fort/Adjutant/native/internal/sharkfinwatch"
)

// The host and its sessions.
type (
	// Host runs the sessions. Create one with NewHost.
	Host = sharedhost.Host
	// Options configures a Host.
	Options = sharedhost.Options
	// HostStats is a snapshot of a Host.
	HostStats = sharedhost.HostStats
	// Session configures one session, from its wake to its eviction.
	Session = sharedhost.Session
	// SessionKey names a session by the immutable IDs of its Fort and agent.
	SessionKey = sharedhost.SessionKey
	// Event is something an agent is woken for, such as a message.
	Event = sharedhost.Event
)

// ErrClosed is returned for a Host that is closing.
var ErrClosed = sharedhost.ErrClosed

// NewHost returns a Host without sessions. Call Host.ResumePending once to wake
// the agents with events left by an earlier Host, and Host.Close at the end.
func NewHost(opts Options) (*Host, error) { return sharedhost.NewHost(opts) }

// The state of the sessions.
type (
	// PendingStore keeps the events that no completed turn has handled yet.
	PendingStore = sharedhost.PendingStore
	// HandoffStore keeps the latest handoff note of each session.
	HandoffStore = sharedhost.HandoffStore
	// CursorStore keeps how far the messages for each session were read.
	CursorStore = sharedhost.CursorStore

	// MemPendingStore is a PendingStore in memory.
	MemPendingStore = sharedhost.MemPendingStore
	// MemHandoffStore is a HandoffStore in memory.
	MemHandoffStore = sharedhost.MemHandoffStore
	// MemCursorStore is a CursorStore in memory.
	MemCursorStore = sharedhost.MemCursorStore
)

// NewMemPendingStore returns an empty store that never touches a disk.
func NewMemPendingStore() *MemPendingStore { return sharedhost.NewMemPendingStore() }

// NewMemHandoffStore returns an empty store that never touches a disk.
func NewMemHandoffStore() *MemHandoffStore { return sharedhost.NewMemHandoffStore() }

// NewMemCursorStore returns an empty store that never touches a disk.
func NewMemCursorStore() *MemCursorStore { return sharedhost.NewMemCursorStore() }

// Tools and authorization.
type (
	// ToolRegistry holds the tools of a session: the only ones that the model
	// is told about and that can run. Create one with NewToolRegistry.
	ToolRegistry = loop.ToolRegistry
	// ToolHandler runs one call of a tool.
	ToolHandler = loop.ToolHandler
	// Authorization is the result of refreshing what an agent may see and do.
	Authorization = loop.Authorization
	// AuthorizationRefresher refreshes the authorization of a session. With an
	// error nothing is sent and no tool runs.
	AuthorizationRefresher = loop.AuthorizationRefresher
)

var (
	// ErrAuthorizationRevoked ends a turn whose conversation was discarded.
	ErrAuthorizationRevoked = loop.ErrAuthorizationRevoked
	// ErrAuthorizationUnverified ends a turn that could not be authorized.
	ErrAuthorizationUnverified = loop.ErrAuthorizationUnverified
)

// NewToolRegistry returns a registry with the control tools that every session
// needs (save_handoff and record_summary), and nothing else.
func NewToolRegistry() *ToolRegistry { return loop.NewToolRegistry() }

// The model.
type (
	// Completer answers the requests of a session: see NewCompleter. One of
	// your own returns an error that wraps ErrContextOverflow when a request
	// is too long, so that the session compacts its history.
	Completer    = loop.Completer
	ChatRequest  = llm.ChatRequest
	ChatResponse = llm.ChatResponse
	Message      = llm.Message
	Image        = llm.Image
	Tool         = llm.Tool
	ToolFunction = llm.ToolFunction
	ToolCall     = llm.ToolCall
	FunctionCall = llm.FunctionCall
	Usage        = llm.Usage
	// Config has the limits of a session and, for NewCompleter, its model and
	// provider. Get one from LoadConfig, which sets the defaults. Settings of
	// local tools, such as the workspace, do nothing here.
	Config = config.Config
)

// ErrContextOverflow means that a request does not fit the context window.
var ErrContextOverflow = llm.ErrContextOverflow

// LoadConfig reads a Config from the ADJUTANT_* settings that lookup returns,
// which are the environment variables of adjutant-native. lookup need not read
// the environment: sessions can have settings of their own.
func LoadConfig(lookup func(name string) (value string, ok bool)) (Config, error) {
	return config.LoadFromLookup(lookup)
}

// NewCompleter returns the client for the provider and harness of c.
func NewCompleter(c Config) (Completer, error) { return completer.New(c, nil) }

// Repository tools.
type (
	// CombineReader reads exact revisions of repositories in Combine with the
	// credentials of one session.
	CombineReader = combineread.Client
	// CombineConfig is how one session reaches Combine.
	CombineConfig = combineread.Config
	// CombineSearchRequest is a search for CombineReader.SearchRevision.
	CombineSearchRequest = combineread.SearchRevisionRequest
	// CombineStatusError is a refusal by Combine.
	CombineStatusError = combineread.StatusError
)

// NewCombineReader returns a CombineReader for c.
func NewCombineReader(c CombineConfig) (*CombineReader, error) { return combineread.New(c) }

// RegisterCombineTools adds repo_resolve_revision, repo_list_tree,
// repo_read_file and repo_search to registry.
func RegisterCombineTools(registry *ToolRegistry, reader *CombineReader) error {
	return combineread.RegisterTools(registry, reader)
}

// The compute tool.
type (
	// ComputeSubmitter submits work that runs elsewhere.
	ComputeSubmitter = computesubmit.Submitter
	// ComputeConfig is how one session reaches its submission service.
	ComputeConfig  = computesubmit.Config
	ComputeRequest = computesubmit.Request
	ComputeTarget  = computesubmit.Target
	ComputeReceipt = computesubmit.Receipt
	// ComputeRefusedError means that the work does not run.
	ComputeRefusedError = computesubmit.RefusedError
	// ComputeUncertainError means that the work may or may not run.
	ComputeUncertainError = computesubmit.UncertainError
)

// NewHostedComputeSubmitter returns a submitter that posts to ComputeConfig.URL
// itself, an endpoint that authorizes the work and passes it on.
func NewHostedComputeSubmitter(c ComputeConfig) (ComputeSubmitter, error) {
	return computesubmit.NewHostedSubmitter(c)
}

// NewDirectComputeSubmitter returns a submitter for the Nexus whose base URL is
// ComputeConfig.URL.
func NewDirectComputeSubmitter(c ComputeConfig) (ComputeSubmitter, error) {
	return computesubmit.NewDirectSubmitter(c)
}

// RegisterComputeTool adds run_compute to registry.
func RegisterComputeTool(registry *ToolRegistry, submitter ComputeSubmitter) error {
	return computesubmit.RegisterTool(registry, submitter)
}

// Messages from Sharkfin.
type (
	// SharkfinWatcher holds one connection to Sharkfin per agent.
	SharkfinWatcher = sharkfinwatch.Watcher
	// SharkfinOptions configures a SharkfinWatcher.
	SharkfinOptions = sharkfinwatch.Options
	// SharkfinSubscription is how one agent reaches Sharkfin.
	SharkfinSubscription = sharkfinwatch.Subscription
	// Deliverer takes the events of a SharkfinWatcher: a *Host.
	Deliverer = sharkfinwatch.Deliverer
)

// NewSharkfinWatcher returns a watcher without subscriptions. Close it before
// the Host.
func NewSharkfinWatcher(opts SharkfinOptions) (*SharkfinWatcher, error) {
	return sharkfinwatch.New(opts)
}

// Pauses.
type (
	// Gate pauses the sessions it is given to (Options.Gate) with SetHivePause.
	// Agents of different Forts need gates of their own.
	Gate = hold.Gate
	// GateOptions configures a Gate. Without a Store it keeps its state in
	// memory only, as a stateless deployment must.
	GateOptions = hold.Options
	// HivePause is a pause state, as Hive counts it.
	HivePause = hold.HivePause
	// PauseMode is how a pause treats the turn that is running.
	PauseMode = hold.PauseMode
)

const (
	// PauseAfterTurn lets the running turn finish.
	PauseAfterTurn = hold.PauseAfterTurn
	// PauseImmediate cancels the running turn and drops its events.
	PauseImmediate = hold.PauseImmediate
)

// NewGate returns an open Gate.
func NewGate(opts GateOptions) *Gate { return hold.New(opts) }
