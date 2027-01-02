// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/acpclient"
	"github.com/Work-Fort/Adjutant/acp/internal/auth"
	"github.com/Work-Fort/Adjutant/acp/internal/check"
	"github.com/Work-Fort/Adjutant/acp/internal/claudebackup"
	"github.com/Work-Fort/Adjutant/acp/internal/config"
	"github.com/Work-Fort/Adjutant/acp/internal/cron"
	"github.com/Work-Fort/Adjutant/acp/internal/device"
	"github.com/Work-Fort/Adjutant/acp/internal/drain"
	"github.com/Work-Fort/Adjutant/acp/internal/flowclient"
	"github.com/Work-Fort/Adjutant/acp/internal/gitauthor"
	"github.com/Work-Fort/Adjutant/acp/internal/guard"
	"github.com/Work-Fort/Adjutant/acp/internal/handinreport"
	"github.com/Work-Fort/Adjutant/acp/internal/handoff"
	"github.com/Work-Fort/Adjutant/acp/internal/hive"
	"github.com/Work-Fort/Adjutant/acp/internal/hold"
	"github.com/Work-Fort/Adjutant/acp/internal/holdclient"
	"github.com/Work-Fort/Adjutant/acp/internal/hook"
	"github.com/Work-Fort/Adjutant/acp/internal/idle"
	"github.com/Work-Fort/Adjutant/acp/internal/livez"
	"github.com/Work-Fort/Adjutant/acp/internal/network"
	"github.com/Work-Fort/Adjutant/acp/internal/privdrop"
	"github.com/Work-Fort/Adjutant/acp/internal/profileboot"
	"github.com/Work-Fort/Adjutant/acp/internal/retry"
	"github.com/Work-Fort/Adjutant/acp/internal/runtimeswitch"
	"github.com/Work-Fort/Adjutant/acp/internal/skills"
	"github.com/Work-Fort/Adjutant/acp/internal/spawn"
	"github.com/Work-Fort/Adjutant/acp/internal/toolfs"
	"github.com/Work-Fort/Adjutant/acp/internal/toolsock"
	"github.com/Work-Fort/Adjutant/acp/internal/watch"
	"github.com/Work-Fort/Adjutant/acp/internal/websearch"
	"github.com/Work-Fort/Adjutant/acp/internal/worker"
	"github.com/Work-Fort/Adjutant/acp/internal/workrecord"
	"github.com/Work-Fort/Adjutant/acp/internal/workspace"
	"github.com/Work-Fort/Adjutant/acp/internal/wrapup"
)

const defaultBootstrapPrompt = `You are a WorkFort agent running inside a container environment.
Use bash and installed CLI utilities (such as sharkfin, hive, git, mise, jq, and curl) directly.
Always reply to Sharkfin messages before starting work, and never print or commit secret keys or credentials.`

const defaultWorkerBootstrapPrompt = `You are a one-shot ephemeral WorkFort worker spawned by Flow for a single work item.
Use bash and installed CLI utilities (such as flow, combine, hive, git, mise, jq, and curl) directly.
There is no Sharkfin chat loop: do not run sharkfin watch or wait for messages; execute the assigned work item below and finish by submitting it for review.
Never print or commit secret keys, credentials, or internal deployment hostnames.`

// workerBootstrapPromptNoGit is defaultWorkerBootstrapPrompt for a work item
// without a git repository (FLOW_WORKER_OUTPUT=none).
const workerBootstrapPromptNoGit = `You are a one-shot ephemeral WorkFort worker spawned by Flow for a single work item.
Use bash and installed CLI utilities (such as flow, hive, jq, and curl) directly.
There is no Sharkfin chat loop: do not run sharkfin watch or wait for messages; execute the assigned work item below, deliver the result the way it says, and finish by handing it in.
Never print or deliver secret keys, credentials, or internal deployment hostnames.`

// sessionRetryInterval spaces retries of a burst that could not be handed to an
// ACP session. A new message retries immediately.
const sessionRetryInterval = 30 * time.Second

// Waits between retries of kept messages, replaced by tests.
var retryFirstWait, retryMaxWait = retry.FirstWait, retry.MaxWait

// The time limit of a worker, replaced by tests.
var startLimits = wrapup.StartLimits

// The clock of schedules, replaced by tests.
var (
	cronNow     = time.Now
	cronMaxWait = cron.DefaultMaxWait
)

// Notices put before the next prompt of a session whose turn was cut short.
const (
	redirectRecovery      = "The runner, not a person, ended that turn. Background subagents and tasks may have stopped too. Check their status and restart only those that stopped and are still needed, unless the new message says otherwise."
	redirectedNotice      = "[Your previous turn was redirected mid-turn by an urgent user message (earlier session context preserved); address it promptly and report current status. " + redirectRecovery + "]\n\n"
	interruptedTurnNotice = "[Your previous turn was interrupted by an urgent user message; address it promptly and report current status. " + redirectRecovery + "]\n\n"
	stoppedSelfTurnNotice = "[A turn you started by yourself, for example because a background task ended, was stopped because of a restart that did not happen; check your background tasks and carry on.]\n\n"
	pausedSelfTurnNotice  = "[A turn you started by yourself, for example because a background task ended, was stopped because all work was paused; check your background tasks and carry on.]\n\n"
)

func main() {
	// The vsock transport is for isolated standalone adjutant-native runs
	// only: refuse it before any agent, network or helper starts.
	if name := vsockBaseURLSet(os.Getenv); name != "" {
		fmt.Fprintf(os.Stderr, "adjutant-acp: %s uses vsock://, which only a standalone adjutant-native --prompt-file run may use\n", name)
		os.Exit(2)
	}
	if isHelper(os.Args) && os.Geteuid() == 0 {
		fmt.Fprintln(os.Stderr, "adjutant-acp: helpers do not run as root")
		os.Exit(2)
	}
	privdrop.RunHelper(os.Args)     // the teardown reaper and the old-state reader exit here
	toolfs.RunHelper(os.Args)       // operations on the tool user's files exit here
	claudebackup.RunHelper(os.Args) // the reader of Claude's conversations for the backup exits here
	drain.RunHelper(os.Args)        // the lister of the tool user's credential refs exits here
	if code, ok := websearch.Dispatch(os.Args, websearchCommand, os.Stdout, os.Stderr); ok {
		os.Exit(code)
	}
	if isVersionCommand(os.Args[1:]) {
		printVersion(os.Stdout)
		os.Exit(0)
	}
	if len(os.Args) > 1 && os.Args[1] == skills.Command {
		os.Exit(skills.RunCLI(os.Args[2:], os.Stdout, os.Stderr))
	}
	if len(os.Args) > 1 && os.Args[1] == cron.Action {
		os.Exit(cron.RunCLI(os.Args[2:], os.Getenv, os.Stdout, os.Stderr))
	}
	if len(os.Args) > 1 && os.Args[1] == "models" {
		startAsToolUser() // it only runs provider CLIs
		os.Exit(runModels(os.Args[2:], os.Stdout))
	}
	// `drain` is a pure socket client: it must never drop privileges or migrate
	// state, also when exec'd as root (it finds the runner's socket by itself).
	if len(os.Args) > 1 && os.Args[1] == "drain" {
		os.Exit(drain.RunCLI(os.Args[2:], os.Getenv, os.Stdout, os.Stderr))
	}
	if keeperRequested(os.Args[1:], os.Getenv) {
		startAsToolUser()
	} else {
		setupIsolation()
	}
	if len(os.Args) > 1 && os.Args[1] == check.Command {
		os.Args = append([]string{os.Args[0], "--" + check.Command}, os.Args[2:]...)
		os.Exit(run())
	}
	if code, handled := drain.Dispatch(os.Args, os.Getenv, os.Stdout, os.Stderr); handled {
		os.Exit(code)
	}
	split := isolation.Dropped && isolation.Err == nil
	stateDir := os.Getenv("ADJUTANT_STATE_DIR") // set by setupIsolation if split
	if split {
		takeSwitchedState(stateDir, privateStateDir())
	}
	code := run()
	if split && code == runtimeswitch.ExitCode {
		giveSwitchedState(stateDir, privateStateDir())
	}
	teardownIsolation()
	os.Exit(code)
}

type turnGuard struct {
	mu        sync.Mutex
	active    bool
	startedAt time.Time
	cancel    context.CancelFunc
	preempted atomic.Bool
}

func (g *turnGuard) begin(cancel context.CancelFunc) {
	g.preempted.Store(false)
	g.mu.Lock()
	g.active = true
	g.startedAt = time.Now()
	g.cancel = cancel
	g.mu.Unlock()
}

func (g *turnGuard) end() {
	g.mu.Lock()
	g.active = false
	g.cancel = nil
	g.mu.Unlock()
}

func (g *turnGuard) tryPreempt(grace time.Duration, urgent bool) bool {
	if !urgent {
		return false
	}
	g.mu.Lock()
	if !g.active || (grace > 0 && time.Since(g.startedAt) < grace) {
		g.mu.Unlock()
		return false
	}
	cancel := g.cancel
	g.preempted.Store(true)
	g.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	return true
}

func (g *turnGuard) takePreempted() bool {
	return g.preempted.Swap(false)
}

// startAsToolUser is becomeToolUser for main. The provider CLIs it then runs get
// none of the keeper's access to the WorkFort services.
func startAsToolUser() {
	if err := becomeToolUser(); err != nil {
		log.Printf("adjutant-acp: %v", err)
		os.Exit(1)
	}
	spawn.WithholdServices()
}

func run() (exitCode int) {
	log.SetFlags(log.LstdFlags | log.LUTC)
	if isolationFailed() {
		return 1
	}
	holdTarget = readHoldTarget(os.Getenv)
	// The handoff writer proof stays inside the runner: a copy inherited from
	// whatever started it reaches no child (spawn denies it as well).
	_ = os.Unsetenv(spawn.HandoffProofEnv)

	fs, flags := newRunnerFlags()
	if err := fs.Parse(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		log.Printf("adjutant-acp: flag error: %v", err)
		if check.Requested(os.Args[1:]) {
			check.Report{Result: check.Failed}.Write(os.Stdout)
		}
		return 2
	}
	if *flags.check {
		if fs.NArg() > 0 || *flags.checkTimeout <= 0 {
			log.Printf("adjutant-acp: --check takes no arguments, and --check-timeout must be positive")
			check.Report{Result: check.Failed}.Write(os.Stdout)
			return 2
		}
		return runCheck(*flags.checkTimeout, os.Stdout)
	}
	if *flags.guardBash {
		return runGuardBash(os.Stdin, os.Stdout, os.Stderr, os.Getenv)
	}
	if err := network.Setup(); err != nil {
		log.Printf("adjutant-acp: network settings: %v", err)
		return 2
	}

	cfg, err := config.Load()
	if err != nil {
		log.Printf("adjutant-acp: config error: %v", err)
		return 1
	}
	if *flags.authKeeper {
		cfg.AuthKeeper = true
	}
	if err := checkStartMode(cfg.AuthKeeper); err != nil {
		log.Printf("adjutant-acp: %s: %v", privdrop.FailureNote, err)
		return 1
	}
	cfg.ApplyWorkerOverrides(*flags.workItem, *flags.flowInstance)
	// The dispatch profile decides the runtime of a worker, not the Hive profile.
	if cfg.WorkerMode() && !cfg.AuthKeeper && handOff(config.DispatchRuntime(os.Getenv(config.DispatchProfileEnv))) {
		return runtimeswitch.ExitCode
	}
	// A worker's dispatch profile replaces the agent's Hive profile. An unusable
	// one never falls back to Hive's profile or the env config.
	dispatch, err := dispatchProfile(cfg, os.Getenv)
	if err != nil {
		log.Printf("adjutant-acp: worker: the dispatch profile cannot be used: %s", profileboot.Sanitize(err))
		return 2
	}
	cfg.Dispatched = dispatch != nil
	// Before anything writes to the agent's folders, and only once: later
	// sessions and profiles of this run keep the answer.
	cfg.SingleRun = singleRun(cfg, os.Getenv, log.Printf)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	if cfg.AuthKeeper {
		return runAuthKeeper(ctx, cfg)
	}
	if cfg.WorkerMode() && cfg.FlowTemplateErr != nil {
		log.Printf("adjutant-acp: worker: config error: %v", cfg.FlowTemplateErr)
		return 2
	}

	logf := func(format string, args ...any) { log.Printf("adjutant-acp: "+format, args...) }
	// A Flow hold on this runner's own attempt latches admission shut and
	// cancels the turn, the agent and its tools; the control loop stays up. A
	// pause of the agent in Hive latches it too (watchHivePause), and cancels
	// only if it is an emergency stop.
	// A hold or pause stored before a restart latches here, before anything is
	// admitted, and stays until Flow releases it or Hive resumes the agent.
	holdGate = hold.New(hold.Options{Logf: logf, Store: holdStore(cfg.StateDir)})
	holdGate.Restore()
	hold.Follow(ctx, holdGate, os.Getenv, logf, nil)
	watchHivePause(ctx, cfg, logf)
	backup := newClaudeBackup(cfg, logf)
	go backup.loop(ctx)
	var live livez.Monitor
	if !cfg.WorkerMode() {
		defer livez.Serve(cfg.HealthAddr, &live, logf).Close()
	}
	// Phones Nexus lends to the VM: offer them to adb before the agent starts,
	// which then inherits NEXUS_DEVICE_ADB and NEXUS_DEVICE_SERIAL,
	// but no ANDROID_SERIAL and no NEXUS_DEVICE_BROWSER: they would go stale.
	// Phones lent or taken back later are followed in the background.
	// adb connects a phone only when a command uses it. A persistent runner
	// disconnects it again between turns, a worker when it exits.
	deviceCtl := startDevices(ctx, device.Options{Logf: logf, OnDemand: true})
	defer deviceCtl.Close()

	asleep.Store(false) // set only by this run going to sleep
	webhooks = startWebhooks(cfg, logf)
	setWebhookAgent(cfg.AgentName)
	setWebhookAgentID("")                   // until Hive provides it
	var beforeDrained func(context.Context) // set once the turn loop exists
	// Flow's wake stream follows the drain through wakeGate, which keeps wakes
	// coming during a sleep drain so that one cancels the sleep.
	wakeGate := &idle.Gate{}
	ctl := drain.NewController(drain.Options{
		IdleTimeout:   cfg.DrainIdleTimeout,
		AuthShareDir:  cfg.AuthShareDir,
		SecretsDir:    cfg.SecretsDir,
		ExtraScanRefs: extraScanRefs(logf),
		BeforeDrained: func(ctx context.Context) {
			if beforeDrained != nil {
				beforeDrained(ctx)
			}
		},
		BackgroundTasks: runningBackgroundTasks,
		Logf:            logf,
		OnChange: func(ch drain.Change) {
			onStateChange(ch)
			wakeGate.Notify()
		},
	})
	wakeGate.Drain = ctl
	defer stopWebhooks(ctl, cfg.Webhook.Timeout)
	announceStart(ctl)
	live.SetController(ctl)

	// openDrain starts answering `adjutant drain`. It is called again later in
	// case another runner still had the socket.
	var drainServer *drain.Server
	var toolServer *toolsock.Server
	var cronManager atomic.Pointer[cron.Manager] // nil until schedules run
	defer func() { drainServer.Close(); toolServer.Close() }()
	openDrain := func() {
		if toolServer == nil {
			srv, err := serveToolSocket(cfg, map[string]toolsock.Handler{
				cron.Action: func(payload json.RawMessage) (any, error) {
					if m := cronManager.Load(); m != nil {
						return m.Handle(payload)
					}
					if cfg.WorkerMode() {
						return nil, errors.New("one-shot workers have no schedules; finish the work item instead")
					}
					if flowclient.Enabled(os.Getenv) {
						return nil, errors.New("Flow keeps the schedules: run `adjutant cron` with FLOW_URL set")
					}
					return nil, errors.New("the runner is still starting and cannot change schedules yet")
				},
			})
			if err != nil {
				log.Printf("adjutant-acp: schedule changes unavailable: tool socket: %v", err)
			} else {
				toolServer = srv
			}
		}
		if drainServer != nil {
			return
		}
		refusal := ""
		if cfg.WorkerMode() {
			refusal = drain.WorkerRefusal
		}
		srv, err := drain.Serve(cfg.DrainSocket, ctl, refusal, nil)
		if err != nil {
			log.Printf("adjutant-acp: drain control unavailable: %v", err)
			return
		}
		drainServer = srv
	}
	openDrain()
	endBoot := ctl.HoldBoot(ctx)
	booting := true
	defer func() {
		// A drained runner does not exit on its own, also if a boot step fails.
		// A hand-over is no failure: the supervisor must see its exit code.
		if booting && exitCode != 0 && exitCode != runtimeswitch.ExitCode && !ctl.WaitRunning(ctx) {
			log.Printf("adjutant-acp: shutting down")
			exitCode = 0
		}
	}()

	base := cfg // env config, before any profile
	agentName := cfg.AgentName
	var prov hive.ProvisioningResponse
	var bindings toolBindings // Hive tool bindings, for websearch
	// handoffContextRef is the boot provisioning's handoff writer proof
	// (secret). It stays the one of this boot also when provisioning is read
	// again, so that Hive refuses notes derived from history built with
	// permissions the agent has lost since.
	var handoffContextRef string
	// bootScopeFallback: the boot answer came from /v1/agents/me (HTTP 403,
	// no provisioning scope), so a 403 later is not a revocation.
	bootScopeFallback := false
	// revokeHandoff drops a pending handoff note once Hive rejects the
	// agent's authorization (set when the note keeper opens).
	handoffRevoked := false
	// sessions names the live session on disk, for the next boot to continue
	// it; nil (does nothing) in worker mode.
	sessions := newSessionStore(cfg, logf)
	defer func() {
		if exitCode == runtimeswitch.ExitCode {
			sessions.clear("another runtime takes over") // and goes on without it
		}
	}()
	// recent is the list of recent messages for the first turn after a boot
	// that opened a new session (coldBoot): nil (empty) in worker mode, for a
	// session that was resumed, and once a turn had it.
	var recent *watch.Recent
	coldBoot := false
	const rejected = "Hive rejected the agent's authorization"
	revokeHandoff := func() {
		handoffRevoked = true
		recent = nil
		sessions.clear(rejected)
	}
	hookAgent := resolvePromptDoneAgent(cfg, prov)
	if cfg.HiveURL != "" {
		prov, err = fetchProvisioning(ctx, base, cfg.HiveRetryAttempts, hive.ProvisioningQuery{})
		setWebhookAgentID(prov.Agent.ID)
		if err != nil {
			if errors.Is(err, hive.ErrRuntimeMismatch) && !cfg.Dispatched && handOff(provisionedRuntime(prov)) {
				return runtimeswitch.ExitCode
			}
			log.Printf("adjutant-acp: hive bootstrap failed: %v", err)
			if errors.Is(err, hive.ErrRuntimeMismatch) {
				return 2
			}
			if hive.AuthorizationRejected(err) {
				sessions.clear(rejected)
			}
			return 1
		}
		if !cfg.Dispatched && handOff(provisionedRuntime(prov)) {
			return runtimeswitch.ExitCode
		}
		bindings.Set(prov.ToolBindings)
		bootScopeFallback = prov.ScopeFallback
		handoffContextRef = prov.HandoffContextRef
		if prov.Agent.Name != "" {
			agentName = prov.Agent.Name
			setWebhookAgent(agentName)
		}
		hookAgent = resolvePromptDoneAgent(cfg, prov)
	}
	if dispatch != nil {
		prov.Profile = dispatch
		log.Printf("adjutant-acp: worker: using the dispatch profile (account=%s, harness=%s, model=%s) instead of the Hive profile", dispatch.Account, dispatch.Harness, dispatch.Model)
	}

	var signIn *signInWait
	var rotation *signInRotation
	// creds remembers the shared credentials copied for this runner, so that an
	// agent's own rewrite of its copy (agy refreshes its token on every run) is
	// not taken for a new shared sign-in.
	creds := auth.NewSyncTracker()
	var trace *sessionTrace
	var record *workrecord.Recorder // nil (does nothing) unless this is a worker
	if cfg.WorkerMode() {
		signIn = &signInWait{left: workerSignInWait}
		rotation = &signInRotation{}
		record = newWorkRecord(cfg)
		if sink := flowclient.WorkerTrace(ctx, cfg.FlowWorkItemID, record.Secret); sink != nil {
			trace = &sessionTrace{sink: sink, handIn: cfg.FlowTemplate.HandIn}
			defer sink.Close()
		}
	}
	var procEnv []string
	var procBase []string       // procEnv without the agent's own variables
	var author gitauthor.Author // of a worker
	// The metadata of the current session for the messages the agent sends
	// (see publishMetadata): workers share their Sharkfin identity, and
	// Sharkfin does not copy presence into a message's account.
	var senderMetadata *watch.MetadataFile // nil (does nothing) without a state directory
	if path := senderMetadataPath(cfg); path != "" {
		senderMetadata = &watch.MetadataFile{Path: path, Mode: toolFileMode(), Logf: logf}
	}
	// handIn holds a worker's hand-in while Sharkfin messages wait for it.
	var handIn atomic.Pointer[watch.HandInGate]
	// reporter posts a worker's hand-in report (nil unless a worker).
	var reporter *handinreport.Sender
	// setup does everything before the first session for the current cfg.
	setup := func() (code int, ok bool) {
		addRecordSecrets(record, cfg)
		if !cfg.FromProfile { // otherwise checked by ApplyProfile
			if code, ok := waitForEnvAgent(ctx, cfg, ctl, signIn, record); !ok {
				return code, false
			}
			if err := signIn.sync(ctx, cfg, creds); err != nil {
				if cfg.WorkerMode() && ctx.Err() != nil {
					log.Printf("adjutant-acp: worker: shutdown signal received while waiting for a sign-in; exiting")
					return 0, false
				}
				log.Printf("adjutant-acp: shared credential sync failed: %v", err)
				if cfg.WorkerMode() && errors.Is(err, auth.ErrNoCredentials) {
					return exitNoSignIn(record, cfg), false
				}
				return 1, false
			}
		}

		if !ctl.WaitRunning(ctx) {
			log.Printf("adjutant-acp: shutting down")
			return 0, false
		}
		if err := workspace.Sync(ctx, cfg.Workspace, cfg.GitRepo, cfg.GitBranch, toolHelperDir(cfg.StateDir), cfg.GitSSHKeyFile, cfg.GitTokenFile); err != nil {
			log.Printf("adjutant-acp: workspace sync failed: %v", err)
			return 1, false
		}

		gitEnv, err := workspace.GitEnv(toolHelperDir(cfg.StateDir), cfg.GitSSHKeyFile, cfg.GitTokenFile)
		if err != nil {
			log.Printf("adjutant-acp: git env setup failed: %v", err)
			return 1, false
		}

		procEnv = append([]string{}, gitEnv...)
		if cfg.WorkerMode() {
			author = workerAuthor(ctx, cfg, gitEnv)
			procEnv = append(procEnv, author.Env...)
			// The Bash guard hook asks the runner on this socket.
			procEnv = append(procEnv, watch.HandInSocketEnv+"="+handInSocket(cfg))
			procEnv = append(procEnv, cfg.FlowTemplate.HandInEnviron()...)
			if reporter == nil {
				reporter = newHandInReporter(ctx, cfg)
			}
			procEnv = append(procEnv, reporter.Environ()...)
		}
		if senderMetadata != nil {
			// Not what an earlier run or session left there: the next
			// publishMetadata writes the snapshot of the new session.
			senderMetadata.Remove()
			procEnv = append(procEnv, watch.SenderMetadataEnv+"="+senderMetadata.Path)
		}
		agentEnv, err := prepareAgent(cfg)
		if err != nil {
			log.Printf("adjutant-acp: %v", err)
			return 1, false
		}
		procBase = slices.Clip(procEnv)
		procEnv = append(procBase, agentEnv...)
		return 0, true
	}

	memoryBudget := hive.MemoryBudget{
		Org:     cfg.HiveOrgMemoryMaxBytes,
		Team:    cfg.HiveTeamMemoryMaxBytes,
		Project: cfg.HiveProjectMemoryMaxBytes,
		Agent:   cfg.HiveMemoryMaxBytes,
	}
	compose := func(name string, p hive.ProvisioningResponse) string {
		if cfg.WorkerMode() {
			return composeWorkerBootstrapPrompt(cfg.FlowTemplate.NoGit, name, p, memoryBudget)
		}
		return composeBootstrapPrompt(cfg.BootstrapFile, name, p, memoryBudget)
	}
	bootstrap := compose(agentName, prov)

	// Until the first turn, also while a profile cannot be used, this is idle.
	state := watch.StartStateReporter(watch.StateOptions{
		SharkfinBin: cfg.SharkfinBin,
		WorkItem:    cfg.FlowWorkItemID,
		WorkingOnly: cfg.WorkerMode(),
		Logf:        logf,
	})
	defer state.Close()

	// Workers of a project share one Sharkfin identity and can run on different
	// models, so each would put its own model on the messages of the others.
	// Workers put it on each message they send instead, through a file.
	var metadata *watch.MetadataPublisher // nil (does nothing) in worker mode
	if !cfg.WorkerMode() {
		metadata = &watch.MetadataPublisher{SharkfinBin: cfg.SharkfinBin, Logf: logf}
	}

	// running is what Hive is told about the live session (see runningQuery);
	// empty until a session has reported its model.
	var running atomic.Pointer[hive.ProvisioningQuery]
	runQuery := func() hive.ProvisioningQuery {
		if q := running.Load(); q != nil {
			return *q
		}
		return hive.ProvisioningQuery{}
	}
	// provSent is the query of the fetch that bootstrap is composed from, and
	// provGot its answer.
	var provSent hive.ProvisioningQuery
	provGot := prov

	var client *acpclient.Client
	var sessionID string
	sentBootstrap := false
	sessionStarts := 0
	interruptedNotice := ""  // goes before the next prompt
	var note *handoff.Keeper // nil (does nothing) without Hive and in worker mode
	// noteSuperseded retires a pending handoff note once the conversation it
	// sums up goes on.
	noteSuperseded := func() {
		if note.Superseded(ctx) {
			interruptedNotice = handoff.ResumedNotice + interruptedNotice
		}
	}
	// Hive learns which profile_revision runs here (fail-open, in the
	// background). Workers run on what Flow dispatched and do not report.
	var applied *hive.AppliedReporter
	if !cfg.WorkerMode() {
		applied = hive.NewAppliedReporter(cfg.HiveURL, cfg.HiveToken, cfg.HiveTLS, logf)
	}

	stopSession := func() {
		if client != nil {
			liveClient.Store(nil)
			_ = client.Close()
			client = nil
			sessionID = ""
			sentBootstrap = false
		}
	}
	defer stopSession() // A stopped runner leaves its last presence.

	// Serialize the reader's mid-turn updates with pre-turn retries. Snapshot
	// inside the lock so an old retry cannot overwrite a newer fallback.
	var metadataMu sync.Mutex
	// models reports provider refusals and model changes of the main session.
	models := newModelWatcher(record)
	publishSession := func(c *acpclient.Client, sid, harness, provider string, who profileIdentity) {
		metadataMu.Lock()
		defer metadataMu.Unlock()
		m := agentMetadata(c, harness, provider, who)
		turnSession.Store(&sessionInfo{id: sid, model: m.Model, harnessVersion: m.HarnessVersion})
		metadata.Publish(ctx, m)
		senderMetadata.Write(m)
	}
	publishMetadata := func() {
		publishSession(client, sessionID, cfg.Harness(), cfg.Provider, sessionIdentity(cfg, os.Getenv))
	}

	closeSession := func() {
		if client != nil {
			stopSession()
			publishMetadata() // clear the old selection even if restarting fails
		}
	}
	// resetSession is closeSession for a session that must not go on: the next
	// one is new. After closeSession, the next start continues the conversation
	// if the agent can.
	resetSession := func(why string) {
		sessions.clear(why)
		closeSession()
	}

	// dropStopped forgets the session of an agent that a hold or an emergency
	// stop ended.
	dropStopped := func() {
		if sessionStopped.Swap(false) {
			resetSession("a hold or an emergency stop ended it")
		}
	}

	var startSession func() error
	startSession = func() error {
		dropStopped()
		if client != nil && sessionID != "" {
			return nil
		}
		if sessionStarts > 0 && cfg.HiveURL != "" {
			sent := runQuery()
			refreshed, refErr := refreshProvisioning(ctx, base, 2, sent, bootScopeFallback)
			if refErr != nil {
				// Fail closed: never restart on the bootstrap and tool
				// bindings of before. A rejected authorization also drops
				// the handoff note; an outage is retried with the next start.
				err := restartRefreshError(refErr)
				if errors.Is(err, errRestartAuthorization) {
					revokeHandoff()
				}
				log.Printf("adjutant-acp: not restarting the agent session: %v", err)
				return err
			}
			provSent, provGot = sent, refreshed
			bindings.Set(refreshed.ToolBindings)
			refName := cfg.AgentName
			if refreshed.Agent.Name != "" {
				refName = refreshed.Agent.Name
			}
			setWebhookAgentID(refreshed.Agent.ID)
			hookAgent = resolvePromptDoneAgent(cfg, refreshed)
			bootstrap = compose(refName, refreshed)
		}
		rotation.sessionStarting(cfg)
		if _, err := syncWorkerCredentials(cfg, creds); err != nil {
			return fmt.Errorf("sync shared credentials: %w", err)
		}
		secretEnv, err := agentSecretEnv(cfg)
		if err != nil {
			return err
		}
		for _, entry := range secretEnv {
			_, value, _ := strings.Cut(entry, "=")
			record.AddSecrets([]string{value}, nil)
		}
		env := append(slices.Clip(procEnv), secretEnv...)
		// The tool bindings as they are now: a reload's change reaches the
		// agent's tools when its session next starts.
		env = append(env, bindings.Environ(cfg)...)
		dropEnv := append(cfg.AccountEnv(), cfg.ModelEnv()...)
		if err := holdGate.Admit("agent session start"); err != nil {
			return err
		}
		backup.beforeStart(ctx, cfg)
		var c *acpclient.Client
		if record != nil {
			c, err = acpclient.StartWithLog(&agentLog{w: os.Stderr, record: record}, cfg.ACPBin, cfg.ACPArgs, cfg.Workspace, env, dropEnv...)
		} else {
			c, err = acpclient.Start(cfg.ACPBin, cfg.ACPArgs, cfg.Workspace, env, dropEnv...)
		}
		if err != nil {
			return err
		}
		setHeldSession, err := holdSession(c)
		if err != nil {
			_ = c.Close()
			return err
		}
		c.SetSelfTurnQuiet(cfg.SelfTurnQuiet)
		if cfg.WorkerMode() {
			c.SetHoldCommand(func(command string) bool {
				if !guard.RunsTransition(command, cfg.FlowTemplate.HandIn) {
					return false
				}
				if holdGate.Admit("worker hand-in") != nil {
					return true
				}
				if trace != nil {
					trace.sink.Flush()
				}
				return handIn.Load().HoldQueued()
			})
		}
		if record != nil {
			reader := newUpdateReader(ctx, record)
			reader.trace = trace
			c.SetUpdateFunc(reader.read)
		}
		startLimit := cfg.SessionStartTimeout
		if _, err := callWithin(ctx, "initialize", startLimit, func(ctx context.Context) (struct{}, error) {
			return struct{}{}, c.Initialize(ctx, clientCapabilities(cfg))
		}); err != nil {
			_ = c.Close()
			return err
		}
		if sessionStarts == 0 && !cfg.WorkerMode() {
			log.Printf("adjutant-acp: the agent's session capabilities: session/load=%t, session/resume=%t", c.SupportsLoadSession(), c.SupportsResumeSession())
		}
		sid, bootstrapped := "", false
		if saved, ok := sessions.load(cfg); ok && !c.SupportsLoadSession() {
			sessions.clear("the agent cannot load a session")
		} else if ok {
			_, err := callWithin(ctx, "session/load", startLimit, func(ctx context.Context) (struct{}, error) {
				return struct{}{}, c.LoadSession(ctx, saved.SessionID, cfg.Workspace)
			})
			var answered *acpclient.CallError
			switch {
			case err == nil:
				sid, bootstrapped = saved.SessionID, saved.Bootstrapped
				log.Printf("adjutant-acp: resumed ACP session %s", sid)
			case ctx.Err() != nil: // stopped meanwhile: the next boot tries again
				_ = c.Close()
				return err
			default:
				log.Printf("adjutant-acp: resuming ACP session %s failed; starting a new one: %s", saved.SessionID, profileboot.Sanitize(err))
				// A sign-in or provider limit says nothing about the session. If
				// a new one cannot start either, it is tried again.
				if !errors.As(err, &answered) || !retry.Retryable(startFailureReason(err)) {
					sessions.clear("it cannot be loaded")
				}
				if answered == nil { // the agent is stuck or gone
					_ = c.Close()
					return startSession()
				}
			}
		}
		resumed := sid != ""
		if !resumed {
			sid, err = callWithin(ctx, "session/new", startLimit, func(ctx context.Context) (string, error) {
				return c.NewSession(ctx, cfg.Workspace)
			})
			if err != nil {
				_ = c.Close()
				return err
			}
		}
		setHeldSession(sid)
		requested := ""
		if cfg.SetsModel() {
			requested = cfg.Model
		}
		models.SessionStarted(sid, requested, "")
		if cfg.Model != "" && !cfg.SetsModel() {
			log.Printf("adjutant-acp: model %q on Antigravity: no model set; the agent uses the account's default (%q)", cfg.Model, c.Model())
		}
		if cfg.SetsModel() {
			selected, err := callWithin(ctx, "the model setting", startLimit, func(ctx context.Context) (string, error) {
				return setModelWithRetry(ctx, modelRetryBackoff, sleepContext, func(ctx context.Context) (string, error) {
					return c.SetModel(ctx, sid, cfg.Model)
				})
			})
			if err != nil {
				models.CallFailed(acpclient.ErrorKind(err))
				if resumed && ctx.Err() == nil && !retry.Retryable(startFailureReason(err)) {
					sessions.clear("it does not take the model")
				}
				_ = c.Close()
				return err
			}
			if sessionStarts == 0 {
				log.Printf("adjutant-acp: the agent selected model %q for %q", selected, cfg.Model)
			}
		}
		if cfg.Harness() == config.HarnessClaude {
			log.Print(claudeContextWindowLog(cfg))
		}
		// The real model is known now: the one the agent selected, or else
		// the account's default. If the memory was composed for another, fetch
		// once more (at most once per session start) before the prompt is built.
		realModel := c.Model()
		if realModel == "" {
			realModel = cfg.Model
		}
		if cfg.HiveURL != "" {
			q := runningQuery(cfg, realModel)
			running.Store(&q)
			if needsRefetch(provGot, provSent, q) {
				again, refErr := refreshProvisioning(ctx, base, 2, q, bootScopeFallback)
				if refErr != nil && hive.AuthorizationRejected(refErr) {
					revokeHandoff()
					_ = c.Close()
					err := fmt.Errorf("%w: %w", errRestartAuthorization, refErr)
					log.Printf("adjutant-acp: not starting the agent session: %v", err)
					return err
				}
				if refErr != nil {
					log.Printf("adjutant-acp: provisioning refetch for model %q failed (the memory stays composed for %q): %v", q.Model, provGot.Model, refErr)
				} else {
					provSent, provGot = q, again
					bindings.Set(again.ToolBindings)
					refName := cfg.AgentName
					if again.Agent.Name != "" {
						refName = again.Agent.Name
					}
					setWebhookAgentID(again.Agent.ID)
					hookAgent = resolvePromptDoneAgent(cfg, again)
					bootstrap = compose(refName, again)
				}
			}
			log.Printf("adjutant-acp: hive provisioning: %s", provGot.LogLine())
		}
		modelSessionStarted(models, c, sid, requested)
		client = c
		// Close joins this reader before the next session starts. Capture only
		// immutable session attributes; profile reload can mutate cfg.
		harness, provider, who := cfg.Harness(), cfg.Provider, sessionIdentity(cfg, os.Getenv)
		c.SetModelChangeFunc(func() { publishSession(c, sid, harness, provider, who) })
		liveClient.Store(&taskReporter{client: c, reports: clientCapabilities(cfg) != nil})
		sessionID = sid
		sentBootstrap = bootstrapped // a resumed conversation begins with it
		sessions.save(cfg, sid, sentBootstrap)
		if sentBootstrap {
			noteSuperseded()
		}
		if sessionStarts == 0 {
			coldBoot = !resumed
			if coldBoot {
				recent.Start(ctx)
			} else {
				recent = nil // the conversation has them
			}
		}
		sessionStarts++
		ctl.SetBoot(drain.Boot{ProfileRevision: cfg.ProfileRevision, Ready: true})
		applied.Report(ctx, appliedProfile(cfg))
		return nil
	}

	// ensureSession starts a session if there is none. Call it before each turn:
	// it also publishes a changed model.
	ensureSession := func() error {
		err := startSession()
		publishMetadata()
		return err
	}

	waiter := newProfileWaiter(base, ctl, &prov, agentName, logf)
	ignoredLogged := ""
	startRefused := false // a worker's sign-in, when starting the last session
	waitLogged := false
	for {
		profile := prov.Profile
		if profile == nil {
			cfg = base
			ctl.SetBoot(drain.Boot{})
			if code, ok := setup(); !ok {
				return code
			}
			break
		}
		if ignored := strings.Join(profile.IgnoredKeys(profile.HarnessFor(base.ACPMode)), ", "); ignored != "" && ignored != ignoredLogged {
			ignoredLogged = ignored
			log.Printf("adjutant-acp: the Hive profile has API-only settings, ignored by ACP agents: %s", ignored)
		}

		// An unusable profile never falls back to the env config, which can be
		// another account.
		maxDelay, applied := profileboot.MaxCheckDelay, int64(0)
		next, err := profileConfig(base, profile, creds)
		// A worker's profile cannot become usable while it waits: its mounts
		// are fixed when its VM boots. Only a missing sign-in is waited for.
		if err != nil && cfg.WorkerMode() && !signInMissing(err) {
			record.Finish()
			log.Printf("adjutant-acp: worker: the %s cannot be used; work item %s was NOT handed in: %s", workerProfileKind(dispatch), cfg.FlowWorkItemID, profileboot.Sanitize(err))
			return 2
		}
		if err == nil {
			cfg = next
			if code, ok := setup(); !ok {
				return code
			}
			maxDelay, applied = profileboot.MaxDelay, cfg.ProfileRevision
			if !ctl.WaitRunning(ctx) {
				log.Printf("adjutant-acp: shutting down")
				return 0
			}
			// A runner that boots in a hold or pause waits here.
			for {
				_ = holdWait(ctx, "agent session start")
				if ctx.Err() != nil {
					log.Printf("adjutant-acp: shutting down")
					return 0
				}
				if err = ensureSession(); !startStopped(err) {
					break
				}
			}
			if err == nil {
				dropInactiveCopies(cfg, base)
				log.Printf("adjutant-acp: applied Hive profile (account=%s, harness=%s, model=%s, profile_revision=%d)",
					cfg.Account, cfg.ACPMode, cfg.Model, cfg.ProfileRevision)
				break
			}
			err = fmt.Errorf("the agent did not start: %w", err)
		}
		// A worker waits only briefly for a missing sign-in, without a notice.
		if signIn != nil && signInMissing(err) && ctx.Err() == nil {
			if !waitLogged {
				waitLogged = true
				log.Printf("adjutant-acp: worker: pending-auth — waiting at most %s for the sign-in: %s", signIn.left, profileboot.Sanitize(err))
			}
			if signIn.next(ctx) {
				continue
			}
			if ctx.Err() == nil {
				return exitNoSignIn(record, cfg)
			}
		}
		// Flow can give the work item to a worker on another account.
		if cfg.WorkerMode() && ctx.Err() == nil && startFailureReason(err) == drain.ReasonProviderLimit {
			return exitLimitReached(record, cfg, err)
		}
		// A worker does not wait for another sign-in once the provider refused
		// this one, only for its file to be replaced. Without that wait, shared
		// credentials are synced again for one more attempt.
		if refused := cfg.WorkerMode() && startFailureReason(err) == drain.ReasonSignIn; ctx.Err() == nil && refused {
			if rotation.waits(cfg) {
				if rotation.next(ctx, cfg) {
					continue
				}
				if ctx.Err() != nil {
					log.Printf("adjutant-acp: shutting down")
					return 0
				}
				return exitSignInRefused(record, cfg, err)
			}
			if startRefused || !hasSharedCredentials(cfg) {
				return exitSignInRefused(record, cfg, err)
			}
			startRefused = true
		} else {
			startRefused = false
		}
		// A worker has nothing to wait for (a dispatch profile is not replaced
		// by Hive's, and an ephemeral VM's mounts do not change), except the
		// one more attempt after a refused sign-in. The persistent agent's
		// notice (adjutant drain --status) does not apply to it.
		if cfg.WorkerMode() && ctx.Err() == nil {
			if startRefused {
				continue
			}
			record.Finish()
			log.Printf("adjutant-acp: worker: the agent did not start with the %s; work item %s was NOT handed in: %s", workerProfileKind(dispatch), cfg.FlowWorkItemID, record.Filter(healthDetail(cfg, err)))
			return 1
		}
		// Fail closed: the next attempt starts only on provisioning read
		// again, never on the bootstrap and tool bindings of before. While
		// the refresh fails, the runner keeps waiting and refreshing.
		var latest hive.ProvisioningResponse
		var sent hive.ProvisioningQuery
		for {
			if ctx.Err() == nil {
				openDrain()
				publishMetadata()
				waiter.Failed(ctx, profile.ProfileRevision, applied, err, maxDelay)
			}
			if ctx.Err() != nil {
				log.Printf("adjutant-acp: shutting down")
				return 0
			}
			sent = runQuery()
			var refErr error
			latest, refErr = refreshProvisioning(ctx, base, 2, sent, bootScopeFallback)
			if (refErr == nil || errors.Is(refErr, hive.ErrRuntimeMismatch)) && !cfg.Dispatched && handOff(provisionedRuntime(latest)) {
				return runtimeswitch.ExitCode
			}
			if errors.Is(refErr, hive.ErrRuntimeMismatch) {
				log.Printf("adjutant-acp: hive bootstrap failed: %v", refErr)
				return 2
			}
			if refErr == nil {
				break
			}
			err = restartRefreshError(refErr)
			if errors.Is(err, errRestartAuthorization) {
				revokeHandoff()
			}
			log.Printf("adjutant-acp: not starting the agent session: %v", err)
		}
		prov = latest
		setWebhookAgentID(prov.Agent.ID)
		provSent, provGot = sent, latest
		bindings.Set(latest.ToolBindings)
		if prov.Agent.Name != "" {
			agentName = prov.Agent.Name
			setWebhookAgent(agentName)
		}
		hookAgent = resolvePromptDoneAgent(cfg, prov)
		bootstrap = compose(agentName, prov)
	}
	if !ctl.WaitRunning(ctx) {
		log.Printf("adjutant-acp: shutting down")
		return 0
	}
	log.Printf("adjutant-acp: bootstrapped as %s (bin=%s, mode=%s, workspace=%s)", agentName, cfg.ACPBin, cfg.ACPMode, cfg.Workspace)

	if cfg.HiveURL != "" && !cfg.WorkerMode() {
		store, err := hive.NewHandoffClient(cfg.HiveURL, cfg.HiveToken, cfg.HiveTLS, cfg.HiveRetryInterval, handoffContextRef)
		if err != nil {
			log.Printf("adjutant-acp: handoff notes unavailable: %v", err)
		} else {
			bootNote := prov.Handoff
			if handoffRevoked {
				// Hive rejected the authorization before the keeper opened:
				// Open must not delete a used note either.
				store.DisableWrites()
				bootNote = nil
			}
			note = handoff.Open(ctx, store, bootNote, cfg.StateDir, handoffContextRef != "", logf)
			if handoffRevoked {
				note.Revoke()
			}
			revokeHandoff = func() {
				note.Revoke()
				recent = nil
				sessions.clear(rejected)
			}
			if sentBootstrap { // with a profile, the session runs already
				noteSuperseded()
			}
		}
	}

	// quietAgent runs wait. In an after-turn pause the agent stays up: a turn
	// that it starts by itself meanwhile is stopped, as in a drain. It reports
	// whether one was.
	quietAgent := func(wait func()) bool {
		if !holdGate.Closed() || holdGate.Interrupting() || client == nil {
			wait()
			return false
		}
		stopper := stopSelfTurns(ctx, client, sessionID, func(d time.Duration, status string) {
			log.Printf("adjutant-acp: the agent started a turn by itself while paused; ended it (%s)", status)
			runPromptDone(ctx, cfg, agentName, hookAgent, d, status)
		})
		wait()
		stopped, usable := stopper.finish(ctx)
		if !usable && ctx.Err() == nil {
			resetSession("a turn could not be stopped")
		}
		return stopped
	}

	if cfg.WorkerMode() {
		// Ephemeral worker: no Sharkfin handle claim and no watch loop, only
		// the working state. The control socket only explains that workers cannot
		// be drained.
		booting = false
		return runWorker(ctx, cfg, agentName, workerSession{
			hookAgent: hookAgent,
			signIn:    signIn,
			rotation:  rotation,
			creds:     creds,
			record:    record,
			trace:     trace,
			author:    author,
			handIn:    &handIn,
			reporter:  func() *handinreport.Sender { return reporter },
			bootstrap: func() string { return bootstrap },
			ensure: func() error {
				if err := holdWait(ctx, "worker session start"); err != nil {
					return err
				}
				return ensureSession()
			},
			close: closeSession,
			resumed: func(ctx context.Context) (err error) {
				quietAgent(func() { err = holdWait(ctx, "worker turn") })
				dropStopped()
				return err
			},
			live: func() bool { return client != nil },
			prompt: func(turnCtx context.Context, text string, idle time.Duration) error {
				return holdTurn(turnCtx, "worker turn", func(turnCtx context.Context) error {
					state.Begin()
					defer state.End()
					models.TurnStarted()
					err := client.PromptWithIdle(turnCtx, sessionID, text, idle)
					turnUsage.Store(client.TakePromptUsage())
					modelTurnEnded(models, client, err)
					return err
				})
			},
			client: func() *acpclient.Client { return client },
			follow: func(turnCtx context.Context, idle time.Duration) (st acpclient.SelfTurn, err error) {
				err = holdGate.TryTurn(turnCtx, "worker self turn", func(turnCtx context.Context) error {
					state.Begin()
					defer state.End()
					models.TurnStarted()
					st, err = client.FollowSelfTurn(turnCtx, sessionID, idle)
					return err
				})
				return st, err
			},
		})
	}

	sharkfinHandle := watch.ResolveHandle(agentName, cfg.SharkfinHandle, cfg.SharkfinHandleSet)
	heldHandle := ""
	if ctx.Err() == nil && watch.ClaimHandle(ctx, cfg.SharkfinBin, sharkfinHandle, log.Printf) {
		heldHandle = sharkfinHandle
	}

	// reloadProfile applies a profile saved in Hive with apply_immediately:
	// false between turns, on the same runtime: a new model in the live session
	// if the agent takes it, else, and for another account or harness, in a new
	// session. It keeps the current profile if that session does not start.
	reloadProfile := func(p *config.Profile) error {
		next, err := profileConfig(base, p, creds)
		if err != nil {
			_, _ = syncWorkerCredentials(cfg, creds) // the ones in use
			return err
		}
		agentEnv, err := prepareAgent(next)
		if err != nil {
			_, _ = syncWorkerCredentials(cfg, creds)
			return err
		}
		bindings.Refresh(ctx, next)
		old, oldEnv := cfg, procEnv
		cfg, procEnv = next, append(slices.Clip(procBase), agentEnv...)
		switch {
		case client == nil || sessionID == "":
		case claudeCodeVersionChanged(old, next):
			log.Printf("adjutant-acp: Hive profile_revision %d changes the Claude Code version (%s to %s); restarting Claude Code between turns", next.ProfileRevision, claudeCodeVersionName(old), claudeCodeVersionName(next))
			resetSession("the profile changed")
		case !sameAgent(old, next) || !sameAccount(old, next):
			log.Printf("adjutant-acp: Hive profile_revision %d changes the agent or its account; restarting the ACP session", next.ProfileRevision)
			resetSession("the profile changed")
		case old.ClaudeContextWindow != next.ClaudeContextWindow:
			log.Printf("adjutant-acp: Hive profile_revision %d changes the context window (%d to %d; 0: Claude Code's default); restarting the ACP session", next.ProfileRevision, old.ClaudeContextWindow, next.ClaudeContextWindow)
			resetSession("the profile changed")
		case next.Model != old.Model && next.Harness() == config.HarnessAgy && next.Model == config.DefaultModel:
			// The old named model would stay selected in a live session.
			log.Printf("adjutant-acp: Hive profile_revision %d changes the model to %q (no model set); restarting the ACP session", next.ProfileRevision, next.Model)
			resetSession("the profile changed")
		case next.SetsModel() && next.Model != old.Model:
			selected, err := callWithin(ctx, "the model setting", next.SessionStartTimeout, func(ctx context.Context) (string, error) {
				return setModelWithRetry(ctx, modelRetryBackoff, sleepContext, func(ctx context.Context) (string, error) {
					return client.SetModel(ctx, sessionID, next.Model)
				})
			})
			if err != nil {
				models.CallFailed(acpclient.ErrorKind(err))
				log.Printf("adjutant-acp: the live session did not take model %q (%s); restarting the ACP session", next.Model, profileboot.Sanitize(err))
				resetSession("the profile changed")
			} else {
				modelSelected(models, client, next.Model)
				log.Printf("adjutant-acp: the agent selected model %q for %q in the live session", selected, next.Model)
			}
		}
		if err := startSession(); err != nil {
			closeSession()
			cfg, procEnv = old, oldEnv
			_, _ = syncWorkerCredentials(cfg, creds)
			return fmt.Errorf("the agent did not start: %w", err)
		}
		dropInactiveCopies(cfg, base)
		ctl.SetBoot(drain.Boot{ProfileRevision: cfg.ProfileRevision, Ready: true})
		publishMetadata()
		applied.Report(ctx, appliedProfile(cfg))
		log.Printf("adjutant-acp: now running on Hive profile_revision %d (account=%s, harness=%s, model=%s)",
			cfg.ProfileRevision, cfg.Account, cfg.ACPMode, cfg.Model)
		return nil
	}
	var reloader *profileReloader // nil without a Hive profile
	if cfg.HiveURL != "" && cfg.FromProfile && cfg.ProfileRevision > 0 {
		reloader = &profileReloader{
			Logf:    logf,
			Applied: func() int64 { return cfg.ProfileRevision },
			Fetch: func(ctx context.Context) (*config.Profile, error) {
				p, err := refreshProvisioning(ctx, base, 1, runQuery(), bootScopeFallback)
				return p.Profile, err
			},
			Apply:   func(_ context.Context, p *config.Profile) error { return reloadProfile(p) },
			Skipped: func(ctx context.Context) { applied.Resend(ctx, appliedProfile(cfg)) },
			// A rejected authorization between turns revokes the handoff
			// and closes the live session: the next turn must start a new
			// one on fresh provisioning, which fails closed while Hive
			// still refuses.
			Rejected: func() {
				revokeHandoff()
				closeSession()
			},
		}
	}

	inbox := watch.OpenBurstInbox(filepath.Join(cfg.StateDir, watch.PendingFile), logf)
	// The runner's own notices (reminders of schedules) have their own inbox, so
	// that text in them is never searched for mentions and never preempts a turn.
	noticeInbox := watch.OpenBurstInbox(filepath.Join(cfg.StateDir, watch.PendingJobsFile), logf)
	kept := retry.Open(retry.Options{
		Path:      filepath.Join(cfg.StateDir, retry.File),
		FirstWait: retryFirstWait,
		MaxWait:   retryMaxWait,
		Logf:      logf,
	})
	credentialsSynced := false // by a handoff turn, which keeps its session

	// handoffPrompt reads Hive's handoff prompt before a note is written. It
	// does not soften HTTP 403 to an answer without a profile: a rejected
	// authorization revokes the handoff for this boot and the note is not
	// written.
	handoffPrompt := func(ctx context.Context) (string, error) {
		p, err := refreshProvisioning(ctx, base, 2, runQuery(), bootScopeFallback)
		if hive.AuthorizationRejected(err) {
			revokeHandoff()
		}
		return p.ShutdownHandoffPrompt, err
	}
	// handoffTurn asks the live session for its note: the reply is the note, which
	// the Keeper saves with the writer proof the agent never sees.
	handoffTurn := func(ctx context.Context, prompt string) func(context.Context) (string, error) {
		changed, err := syncWorkerCredentials(cfg, creds)
		if err != nil {
			log.Printf("adjutant-acp: shared credential refresh check failed: %v", err)
		}
		credentialsSynced = credentialsSynced || changed
		turnCtx, cancel := context.WithTimeout(ctx, cfg.HandoffTimeout)
		defer cancel()
		started := time.Now()
		prompt += backgroundTaskNotice(client.BackgroundTasks())
		publishMetadata()
		var text string
		err = holdGate.TryTurn(turnCtx, "handoff turn", func(turnCtx context.Context) (err error) {
			inbox.SetTurnActive(true)
			state.Begin()
			live.Progress()
			models.TurnStarted()
			text, err = client.PromptForText(turnCtx, sessionID, prompt, cfg.IdleTurnTimeout)
			turnUsage.Store(client.TakePromptUsage())
			modelTurnEnded(models, client, err)
			live.Progress()
			state.End()
			inbox.SetTurnActive(false)
			return err
		})
		if errors.Is(err, hold.ErrLatched) { // since the check before the drain
			log.Printf("adjutant-acp: admission is closed by a hold or pause; skipping the handoff turn")
			return func(context.Context) (string, error) { return "", err }
		}
		runPromptDone(ctx, cfg, agentName, hookAgent, time.Since(started), acpTurnStatus(ctx, err, false), err)
		if err == nil {
			sessions.save(cfg, sessionID, sentBootstrap)
			ctl.TurnCompleted() // a failed handoff turn does not count, the drain can have cut it off
		}
		if err != nil {
			log.Printf("adjutant-acp: handoff turn failed: %v", err)
			switch {
			case errors.Is(err, hold.ErrInterrupted) || holdGate.Interrupting():
				resetSession("a hold or an emergency stop ended its turn")
			case !errors.Is(err, acpclient.ErrPromptCancelled):
				closeSession()
			}
		}
		return func(context.Context) (string, error) { return text, err }
	}
	endBoot() // from here on the main loop completes drains
	booting = false
	var selfTurns *selfTurnStopper // during a drain, once the last turn ended
	beforeDrained = func(drainCtx context.Context) {
		defer func() {
			selfTurns = stopSelfTurns(ctx, client, sessionID, func(d time.Duration, status string) {
				log.Printf("adjutant-acp: the agent started a turn by itself during a drain; ended it (%s)", status)
				runPromptDone(ctx, cfg, agentName, hookAgent, d, status)
				if status == hook.StatusOK {
					ctl.TurnCompleted()
				}
			})
		}()
		if cfg.HandoffTimeout <= 0 {
			return
		}
		if kept.Blocked() {
			log.Printf("adjutant-acp: waiting to retry an interrupted turn; skipping the handoff turn, which would fail too")
			return
		}
		if holdGate.Closed() {
			log.Printf("adjutant-acp: admission is closed by a hold or pause; skipping the handoff turn")
			return
		}
		// sentBootstrap: the live session has completed a turn.
		note.Save(drainCtx, client != nil && sentBootstrap, handoffPrompt, handoffTurn)
	}
	if reloader != nil {
		// Before a runtime switch, the live session writes a handoff note,
		// which the other runtime resumes from. During a provider-limit
		// backoff no turn can succeed and the note is skipped; the other
		// runtime starts from its bootstrap.
		reloader.Switch = func(runtime string) bool {
			if runtimeswitch.Target(os.Getenv, config.RuntimeName, runtime) == "" {
				return false
			}
			switch {
			case cfg.HandoffTimeout <= 0, holdGate.Closed():
			case kept.Blocked():
				log.Printf("adjutant-acp: waiting to retry an interrupted turn; switching runtime without a handoff note")
			default:
				note.Save(ctx, client != nil && sentBootstrap, handoffPrompt, handoffTurn)
			}
			return handOff(runtime)
		}
	}
	// With FLOW_URL set, Flow keeps the schedules and sends their firings as
	// wakes over an outbound stream; the local timer does not run.
	var schedules *cron.Manager
	var wakesWG sync.WaitGroup
	if flowclient.Enabled(os.Getenv) {
		cron.WarnLegacy(cfg.StateDir, logf)
		if fc, err := flowclient.NewFromEnv(os.Getenv); err != nil {
			log.Printf("adjutant-acp: flow wakes unavailable: %v", err)
		} else {
			waker := flowclient.NewWaker(flowclient.WakerOptions{
				Client:  fc,
				Notices: noticeInbox,
				Gate:    wakeGate,
				Logf:    logf,
				Health:  cronHealth(ctl),
			})
			wakesWG.Go(func() { waker.Run(ctx) })
		}
	} else {
		schedules = cron.Open(cron.Options{
			StateDir:       cfg.StateDir,
			MaxSchedules:   cfg.CronMaxSchedules,
			MinInterval:    cfg.CronMinInterval,
			MaxPromptBytes: cfg.CronMaxPromptBytes,
			Notices:        noticeInbox,
			Now:            cronNow,
			MaxWait:        cronMaxWait,
			Logf:           logf,
			Health:         cronHealth(ctl),
		})
		cronManager.Store(schedules)
	}
	openDrain()

	var guard turnGuard
	// Read now: a profile reload replaces cfg while the watch runs. A Hive
	// profile does not change these settings.
	sharkfinBin, watchBurst, stateDir, preemptGrace := cfg.SharkfinBin, cfg.WatchBurst, cfg.StateDir, cfg.PreemptGrace
	// With a Hive profile the session runs already; else it starts below, after
	// the watch loop moved the cursor.
	if sessionStarts == 0 || coldBoot {
		recent = watch.NewRecent(watch.RecentOptions{
			SharkfinBin: sharkfinBin,
			StateDir:    stateDir,
			Names:       []string{agentName, prov.Agent.ID},
			Handle:      heldHandle,
			MaxMessages: cfg.RecentMessagesMax,
			MaxBytes:    cfg.RecentMessagesMaxBytes,
			Logf:        logf,
		})
	}
	if coldBoot {
		recent.Start(ctx)
	}
	var watchWG sync.WaitGroup
	watchWG.Add(1)
	go func() {
		defer watchWG.Done()
		watch.StartWatchLoop(ctx, sharkfinBin, watchBurst, stateDir, inbox, func(b string) {
			if ctl.Active() {
				return // never preempt the last turn before a restart
			}
			if guard.tryPreempt(preemptGrace, watch.IsUrgentHumanMention(b, agentName, sharkfinHandle)) {
				log.Printf("adjutant-acp: urgent user mention received mid-turn; cancelling stalled/active turn")
			}
		}, state.WatchRestarted, watch.WatchHealth{
			Stalled:   func(detail string) { ctl.SetCondition(drain.ReasonWatchStalled, detail) },
			Recovered: func() { ctl.ClearCondition(drain.ReasonWatchStalled) },
		}, log.Printf)
	}()
	defer func() {
		// Each step is bounded by a few seconds; run them together so the
		// process exits well within the 10s a VM stop allows.
		stop()
		var wg sync.WaitGroup
		wg.Go(closeSession)
		wg.Go(state.Close)
		// The role handle is kept across routine restarts: Sharkfin's listen
		// grace covers the gap, and the next boot's claim is a no-op.
		watchWG.Wait()
		wakesWG.Wait()
		schedules.Close()
		// Saves retry here only if one failed earlier (logged).
		_ = inbox.Flush()
		_ = noticeInbox.Flush()
		_ = kept.Flush()
		wg.Wait()
	}()

	// promptFailed reports a failed prompt in the agent's health.
	promptFailed := func(err error) {
		ctl.PromptFailed(failureReason(err, drain.ReasonPromptFailed), healthDetail(cfg, err))
	}

	// followSelfTurn treats a turn that the agent started by itself like a
	// prompted one: same limits, urgent mentions and prompt_done. Messages
	// wait until it ends, because the agent would mix the two turns.
	followSelfTurn := func() {
		log.Printf("adjutant-acp: the agent started a turn by itself")
		publishMetadata()
		turnCtx, cancel := context.WithTimeout(ctx, cfg.PromptTimeout)
		defer cancel()
		var turn acpclient.SelfTurn
		err := holdGate.TryTurn(turnCtx, "self-started turn", func(turnCtx context.Context) (err error) {
			guard.begin(cancel)
			inbox.SetTurnActive(true)
			state.Begin()
			live.Progress()
			models.TurnStarted()
			turn, err = client.FollowSelfTurn(turnCtx, sessionID, cfg.IdleTurnTimeout)
			live.Progress()
			state.End()
			inbox.SetTurnActive(false)
			guard.end()
			return err
		})
		if errors.Is(err, hold.ErrLatched) {
			return // latched since: the turn is stopped while the runner waits
		}
		preempted := guard.takePreempted()
		status := acpTurnStatus(ctx, err, preempted)
		if err == nil && turn.Failed {
			status = hook.StatusError
		}
		runPromptDone(ctx, cfg, agentName, hookAgent, turn.Ended.Sub(turn.Started), status, err)
		log.Printf("adjutant-acp: self-started turn ended (%s)", status)
		if err != nil && (errors.Is(err, hold.ErrInterrupted) || holdGate.Interrupting()) {
			resetSession("a hold or an emergency stop ended its turn")
			return
		}
		switch failure := turnFailure(turnCtx, err, cfg.PromptTimeout); {
		case ctx.Err() != nil || preempted:
		case failure != nil:
			promptFailed(failure)
		case err == nil && turn.Failed:
			promptFailed(errors.New("the agent reported that a turn it started by itself failed"))
		case err == nil:
			sessions.save(cfg, sessionID, sentBootstrap)
			ctl.TurnCompleted()
		}
		switch {
		case err == nil || ctx.Err() != nil:
		case preempted && errors.Is(err, acpclient.ErrPromptCancelled):
			interruptedNotice = redirectedNotice
		case preempted:
			log.Printf("adjutant-acp: cancelling the self-started turn failed (resetting ACP session): %v", err)
			resetSession("a turn could not be cancelled")
			interruptedNotice = interruptedTurnNotice
		default:
			log.Printf("adjutant-acp: self-started turn error (resetting ACP session): %v", err)
			resetSession("a turn failed")
		}
	}

	// The agent is started before the first message, so that `adjutant drain
	// --status --json` can report it as ready. With a profile it already runs.
	nextStart := time.Now()
	live.SetStuckAfter(stuckAfter(cfg))
	// The runner goes to sleep after cfg.SleepAfter of idle waits in a row
	// (idleWait: the last pass ended in one); anything else resets the time.
	sleeper := idle.Timer{Logf: logf}
	idleWait, sleeping := false, false
	var sleptAfter time.Duration
	// Called whenever the loop is about to wait without a turn.
	releaseIdleDevices := func() {
		_, tasks, _ := ctl.BackgroundTasks()
		releaseDevices(deviceCtl, tasks)
	}
	for {
		live.Progress()
		if !idleWait {
			sleeper.Busy()
		}
		idleWait = false
		drainChanged := ctl.Changed()
		if ctx.Err() != nil {
			log.Printf("adjutant-acp: shutting down")
			return 0
		}
		// A Flow hold or a Hive pause latched admission: the inbox, cron notices, retries,
		// profile reloads and session starts all wait; health stays up.
		if holdGate.Closed() {
			releaseIdleDevices()
		}
		waited := false
		if stopped := quietAgent(func() { waited = holdIdle(ctx, &live) }); stopped && sentBootstrap &&
			!strings.Contains(interruptedNotice, pausedSelfTurnNotice) {
			interruptedNotice += pausedSelfTurnNotice
		}
		if waited {
			continue
		}
		if client.SelfTurnPending() {
			followSelfTurn()
			continue
		}
		if ctl.Active() {
			holdCtx, endHold := ctx, func() {}
			if sleeping {
				holdCtx, endHold = idle.Hold(ctx, ctl, logf, inbox.Notify(), noticeInbox.Notify())
			}
			ctl.Hold(holdCtx, func() error {
				live.Progress()
				err := errors.Join(inbox.Flush(), noticeInbox.Flush(), kept.Flush())
				releaseIdleDevices()
				if err == nil {
					live.Idle() // drained
				}
				return err
			})
			endHold()
			if sleeping {
				sleeping = false
				wakeGate.Close()
				if ctx.Err() == nil && idle.FallAsleep(ctl, wakeGate, logf, sleptAfter, func() string {
					return inbox.Pending() + noticeInbox.Pending()
				}) {
					asleep.Store(true) // agent.state_changed: stopped, reason sleep
					return idle.ExitCode
				}
			}
			live.Progress()
			stopped, usable := selfTurns.finish(ctx)
			selfTurns = nil
			if !usable && ctx.Err() == nil {
				resetSession("a turn could not be stopped")
			}
			if note.DrainEnded(ctx) && sentBootstrap {
				interruptedNotice += handoff.CancelledNotice
			}
			if stopped && sentBootstrap {
				interruptedNotice += stoppedSelfTurnNotice
			}
			continue
		}
		var startAgain <-chan time.Time
		if boot := ctl.Boot(); !boot.Ready {
			if !time.Now().Before(nextStart) {
				// An agent whose session cannot start (sign-in or provider
				// error) can still be moved to the other runtime.
				if reloader.Check(ctx); reloader.Switched() {
					return runtimeswitch.ExitCode
				}
				if err := ensureSession(); err != nil && ctx.Err() == nil && !startStopped(err) {
					log.Printf("adjutant-acp: session start failed (next attempt in %s): %v", sessionRetryInterval, err)
					ctl.SetBoot(drain.Boot{
						Error:  profileboot.Sanitize(fmt.Errorf("the agent did not start: %w", err)),
						Reason: startFailureReason(err),
					})
				}
				nextStart = time.Now().Add(sessionRetryInterval)
				continue
			}
			startAgain = time.After(time.Until(nextStart))
		}
		// The first turn after a restart resumes from the handoff note on its
		// own; saved messages follow in the next turn.
		resumeOnly := note.Due()
		if wait := kept.Wait(); !resumeOnly && kept.Held() && (wait > 0 || startAgain != nil) {
			// Newer messages stay in the inbox until the retry. Without an agent
			// there is nothing to retry with.
			var retryDue <-chan time.Time
			if startAgain == nil {
				retryDue = time.After(wait)
			}
			releaseIdleDevices()
			live.Idle()
			select {
			case <-ctx.Done():
			case <-drainChanged:
			case <-client.SelfTurnStarted():
			case <-startAgain:
			case <-retryDue:
			case <-inbox.Notify():
				if startAgain == nil {
					kept.RetryNow("new message")
				}
			}
			continue
		}
		burst, midTurn := "", false
		if !resumeOnly {
			// midTurn: some of these messages arrived while the previous turn
			// ran, which may already have read and answered them.
			burst, midTurn = inbox.NextWithMeta()
		}
		retrying := !resumeOnly && kept.Held()
		// Reminders that fired, also those missed while the runner was down. They
		// are not messages: never searched for mentions and not part of the kept
		// messages, but sent again with a retry (see below).
		notices := noticeInbox.Next()
		if burst == "" && notices == "" && !resumeOnly && !retrying {
			live.Idle()
			idleWait = true
			boot := ctl.Boot()
			_, tasks, _ := ctl.BackgroundTasks()
			if !client.SelfTurnPending() {
				releaseDevices(deviceCtl, tasks)
			}
			due, recheck := sleeper.Observe(idle.Activity{
				Queued:          client.SelfTurnPending(),
				BackgroundTasks: tasks,
				SignIn:          !boot.Ready || boot.AwaitingSignIn,
			}, cfg.SleepAfter, idle.Never(cfg.WorkerMode(), flowclient.Enabled(os.Getenv), provGot.CanWake()))
			if due {
				sleptAfter, sleeping = sleeper.IdleFor(), true
				log.Printf("adjutant-acp: sleep: idle for %s; draining to go to sleep", idle.Minutes(sleptAfter))
				wakeGate.Open()
				ctl.Request()
				continue
			}
			if tasks > 0 {
				recheck = deviceRecheck // their end may come without a signal
			}
			var look <-chan time.Time
			if recheck > 0 {
				look = time.After(recheck)
			}
			select {
			case <-ctx.Done():
			case <-drainChanged:
			case <-client.SelfTurnStarted():
			case <-inbox.Notify():
			case <-noticeInbox.Notify():
			case <-startAgain:
			case <-look:
			}
			continue
		}

		// A profile saved in Hive with apply_immediately: false applies here.
		if reloader.Check(ctx); reloader.Switched() {
			return runtimeswitch.ExitCode
		}

		changed, syncErr := syncWorkerCredentials(cfg, creds)
		if syncErr != nil {
			log.Printf("adjutant-acp: shared credential refresh check failed: %v", syncErr)
		} else if (changed || credentialsSynced) && client != nil {
			log.Printf("adjutant-acp: shared credentials updated; restarting ACP session")
			closeSession()
		}
		credentialsSynced = false

		turnBurst := interruptedNotice + burst
		if retrying {
			turnBurst = interruptedNotice + kept.Prompt(burst)
		}
		if notices != "" {
			turnBurst = strings.TrimLeft(turnBurst+"\n\n"+notices, "\n")
		}
		handed, completed, redirected := false, false, false
		onSent := func() {
			if !handed && !sentBootstrap {
				note.Begin()
			}
			if !handed && !resumeOnly {
				kept.Begin(burst) // saves a retry before the inbox forgets burst
			}
			handed = true
			interruptedNotice = ""
			inbox.Commit()
		}

		// failure is why the last attempt failed, unless it was cancelled. The
		// health counts a message once, however many attempts it took.
		var failure error
		// keep is why the messages are kept for a retry, "" if they are not.
		var keep drain.Reason
		cutOff := false // an urgent mention ended the turn and its session
		for attempt := 0; attempt < 2; attempt++ {
			failure = nil
			live.Progress()
			if err := ensureSession(); err != nil {
				if ctx.Err() != nil {
					return 0
				}
				if startStopped(err) {
					break // latched since: the messages wait for the resume
				}
				log.Printf("adjutant-acp: session start failed: %v", err)
				reason := startFailureReason(err)
				ctl.StartFailed(reason, healthDetail(cfg, fmt.Errorf("the agent session did not start: %w", err)))
				if handed && retry.Retryable(reason) {
					keep = reason
				}
				closeSession()
				break
			}

			promptText := turnBurst
			if !sentBootstrap {
				// Again after a failed turn: its session, which had the list, is gone.
				list := recent.Text(burst + "\n" + kept.Messages() + "\n" + inbox.Pending())
				promptText = firstPrompt(note.Extend(bootstrap), note.Pending(), list, turnBurst, midTurnNotice(midTurn, burst))
			}

			turnCtx, cancel := context.WithTimeout(ctx, cfg.PromptTimeout)
			activeClient := client
			activeSessionID := sessionID
			turnStarted := time.Now()
			err = holdGate.TryTurn(turnCtx, "turn", func(turnCtx context.Context) error {
				guard.begin(cancel)
				inbox.SetTurnActive(true)
				state.Begin()
				live.Progress()
				models.TurnStarted()
				sent := onSent // the warning and the last turn of the budget go after the burst
				err := turnBudget(cfg).Run(turnCtx, promptText, func(ctx context.Context, text string) error {
					defer func() { sent = nil }()
					return activeClient.PromptWithSent(ctx, activeSessionID, text, cfg.IdleTurnTimeout, sent)
				})
				turnUsage.Store(activeClient.TakePromptUsage()) // of all prompts of the turn
				modelTurnEnded(models, activeClient, err)
				live.Progress()
				state.End()
				inbox.SetTurnActive(false)
				guard.end()
				return err
			})
			cancel()
			if errors.Is(err, hold.ErrLatched) {
				break // the burst stays for after the release
			}
			if err != nil && (errors.Is(err, hold.ErrInterrupted) || holdGate.Interrupting()) {
				// A hold or an emergency stop cancelled the turn: it is never
				// resumed or retried, also if the agent runs again by now. The
				// next start is fresh.
				log.Printf("adjutant-acp: turn cancelled by a hold or an emergency stop; it is not resumed")
				runPromptDone(ctx, cfg, agentName, hookAgent, time.Since(turnStarted), hook.StatusCancelled, err)
				resetSession("a hold or an emergency stop ended its turn")
				keep = ""
				break
			}
			// Fail-open, bounded, and detached from ctx so usage still flushes
			// when a SIGTERM (ephemeral worker shutdown) interrupted the turn.
			runPromptDone(ctx, cfg, agentName, hookAgent, time.Since(turnStarted), acpTurnStatus(ctx, err, guard.preempted.Load()), err)
			if err == nil {
				_ = guard.takePreempted()
				sentBootstrap, recent = true, nil
				sessions.save(cfg, activeSessionID, true)
				completed = true
				keep = ""
				if activeClient.StopReason() != "cancelled" {
					ctl.TurnCompleted()
				}
				break
			}
			if ctx.Err() != nil {
				log.Printf("adjutant-acp: shutting down during prompt")
				return 0
			}
			if errors.Is(err, acpclient.ErrPromptCancelled) && guard.takePreempted() {
				sentBootstrap, recent = true, nil
				sessions.save(cfg, activeSessionID, true)
				redirected = true
				keep = ""
				log.Printf("adjutant-acp: turn redirected cleanly (preserving sessionId=%s); delivering queued user message", activeSessionID)
				interruptedNotice = redirectedNotice
				break
			}
			resetSession("a turn failed")

			if !handed {
				log.Printf("adjutant-acp: ACP session rejected the prompt (resetting session): %v", err)
				if !guard.takePreempted() {
					failure = turnFailure(turnCtx, err, cfg.PromptTimeout)
				}
				continue
			}
			if guard.takePreempted() {
				log.Printf("adjutant-acp: turn redirect fell back to fresh session after cancel failure (%v); delivering queued urgent message", err)
				interruptedNotice = interruptedTurnNotice
				keep, cutOff = "", true
				break
			}
			failure = turnFailure(turnCtx, err, cfg.PromptTimeout)
			keep = ""
			if failure != nil {
				if reason := failureReason(failure, drain.ReasonPromptFailed); retry.Retryable(reason) {
					keep = reason
					kept.Save(reason) // the immediate retry below can be cut off
				}
			}
			if errors.Is(err, acpclient.ErrIdleTimeout) {
				log.Printf("adjutant-acp: turn idle timeout (%s); closed stalled ACP session", cfg.IdleTurnTimeout)
				break
			}

			if attempt == 0 && retrySharedPrompt(cfg, err) {
				log.Printf("adjutant-acp: prompt error with shared credentials (re-syncing and retrying once): %v", err)
				reSynced, retrySyncErr := syncWorkerCredentials(cfg, creds)
				if retrySyncErr != nil {
					log.Printf("adjutant-acp: retry credential sync failed: %v", retrySyncErr)
				} else if !reSynced {
					select {
					case <-ctx.Done():
						return 0
					case <-time.After(2 * time.Second):
					}
					_, _ = syncWorkerCredentials(cfg, creds)
				}
				continue
			}

			log.Printf("adjutant-acp: prompt error (resetting ACP session): %v", err)
			break
		}

		if failure != nil {
			promptFailed(failure)
		}

		// Reminders are sent again with messages that are kept for a retry; else
		// the agent has them.
		if !handed || keep != "" {
			noticeInbox.Rollback()
		} else {
			noticeInbox.Commit()
		}
		switch {
		case !handed:
			// No session ever received the burst: keep it and try again later.
			inbox.Rollback()
			if retrying {
				kept.Postpone()
				continue
			}
			select {
			case <-ctx.Done():
			case <-drainChanged:
			case <-inbox.Notify():
			case <-noticeInbox.Notify():
			case <-time.After(sessionRetryInterval):
			}
		case keep != "":
			note.Postpone()
			kept.Fail(keep, 0) // agents do not say when to try again
		case redirected:
			// The turn goes on in the same session, so the next one decides.
		default:
			note.End(ctx, completed)
			if cutOff && kept.Saved() && !resumeOnly {
				kept.Hold() // the next session does not know the messages
			} else {
				kept.Done(completed)
			}
		}
	}
}

// prepareAgent writes the settings of the agent and returns its environment.
func prepareAgent(cfg config.Config) ([]string, error) {
	if cfg.Harness() == config.HarnessCopilot {
		return prepareCopilot(cfg)
	}
	if cfg.Harness() == config.HarnessGrok {
		return prepareGrok(cfg)
	}
	if cfg.Harness() == config.HarnessAgy {
		if err := ensureAgyHooks(cfg.GeminiDir, ""); err != nil {
			// agy runs with --dangerously-skip-permissions, so this hook is
			// its only guard; a hooks file of someone else is kept.
			log.Printf("adjutant-acp: agy guard hook not written: %v", err)
		} else {
			log.Printf("adjutant-acp: agy guard hook is in %s", agyHooksPath(cfg.GeminiDir))
		}
		return nil, nil
	}
	if cfg.Harness() != config.HarnessClaude {
		return nil, nil
	}
	if err := toolfs.MkdirAll(cfg.ClaudeConfigDir); err != nil {
		return nil, fmt.Errorf("claude config dir error: %w", err)
	}
	if cfg.ClaudeSettingsOverlayErr != nil {
		log.Printf("adjutant-acp: claude settings overlay ignored: %s", profileboot.Sanitize(cfg.ClaudeSettingsOverlayErr))
	}
	if err := ensureClaudeSettings(cfg.ClaudeConfigDir, "", cfg.BashDefaultTimeoutMS, cfg.BashMaxTimeoutMS, cfg.ClaudeSettingsOverlay, cfg.ClaudeContextWindow); err != nil {
		log.Printf("adjutant-acp: claude settings update warning: %v", err)
	}
	if line := claudeCodeVersionLine(cfg); line != "" {
		log.Print(line)
	}
	env := []string{"CLAUDE_CONFIG_DIR=" + cfg.ClaudeConfigDir}
	if cfg.ClaudeCodeExecutable != "" {
		env = append(env, "CLAUDE_CODE_EXECUTABLE="+cfg.ClaudeCodeExecutable)
	}
	if cfg.ClaudeContextWindow > 0 {
		// Subagents inherit it.
		env = append(env, config.ClaudeContextWindowEnv+"="+strconv.Itoa(cfg.ClaudeContextWindow))
	}
	if cfg.AnthropicAPIKey != "" {
		env = append(env, "ANTHROPIC_API_KEY="+cfg.AnthropicAPIKey)
	}
	return env, nil
}

// prepareCopilot writes the guard hook of the Copilot CLI and returns its
// environment, without the token (see agentSecretEnv).
func prepareCopilot(cfg config.Config) ([]string, error) {
	if err := toolfs.MkdirAll(cfg.CopilotConfigDir); err != nil {
		return nil, fmt.Errorf("copilot config dir error: %w", err)
	}
	if err := ensureCopilotHooks(cfg.CopilotConfigDir, ""); err != nil {
		// Unlike Claude's settings, the hook is the only guard of the tools
		// that the CLI runs without asking.
		return nil, fmt.Errorf("copilot guard hook: %w", err)
	}
	return []string{"COPILOT_HOME=" + cfg.CopilotConfigDir}, nil
}

// prepareGrok writes the guard hook of the Grok Build CLI and returns its
// environment, without an API key (see agentSecretEnv).
func prepareGrok(cfg config.Config) ([]string, error) {
	if err := toolfs.MkdirAll(cfg.GrokConfigDir); err != nil {
		return nil, fmt.Errorf("grok config dir error: %w", err)
	}
	if err := ensureGrokHooks(cfg.GrokConfigDir, ""); err != nil {
		// The CLI runs shell commands without asking, so the hook is its only
		// guard.
		return nil, fmt.Errorf("grok guard hook: %w", err)
	}
	env := append(grokBaseEnv(cfg.GrokConfigDir),
		// Hooks, MCP servers and plugins of the checked-out repo stay off.
		"GROK_FOLDER_TRUST=1")
	if cfg.GrokSubscription() {
		env = append(env, grokNoAPIKey)
	}
	return env, nil
}

// grokNoAPIKey makes the Grok Build CLI refuse every API key, also one in its
// own files: a subscription never falls back to paid API use.
const grokNoAPIKey = "GROK_DISABLE_API_KEY_AUTH=1"

// grokBaseEnv is the environment of every run of the Grok Build CLI.
func grokBaseEnv(home string) []string {
	return []string{"GROK_HOME=" + home, "GROK_DISABLE_AUTOUPDATER=1", "GROK_TELEMETRY_ENABLED=0"}
}

// agentSecretEnv returns the credentials that the agent gets in its
// environment, read anew for each start so that a rotated token is used. They
// are never in its arguments.
func agentSecretEnv(cfg config.Config) ([]string, error) {
	if cfg.Harness() == config.HarnessGrok && !cfg.GrokSubscription() {
		return []string{"XAI_API_KEY=" + cfg.XAIAPIKey}, nil
	}
	if cfg.Harness() != config.HarnessCopilot {
		return nil, nil
	}
	token, err := cfg.CopilotToken()
	if err != nil || token == "" {
		return nil, err
	}
	return []string{"COPILOT_GITHUB_TOKEN=" + token}, nil
}

// clientCapabilities are what the runner tells the agent about itself.
//
// Outside worker mode, a prompt ends at the agent's final reply also while a
// subagent it started in the background still runs, so messages that arrive
// meanwhile are delivered at once instead of after the subagent. A worker
// keeps the hold: its turn, and the check whether it handed in its work item,
// wait for those subagents.
func clientCapabilities(cfg config.Config) map[string]any {
	if cfg.Harness() == config.HarnessClaude {
		return acpclient.AsyncTaskCapabilities(!cfg.WorkerMode())
	}
	return nil
}

// firstPrompt builds the prompt opening a session: the bootstrap, then the
// resume instruction (while a handoff note is pending), the list of recent
// messages and any new messages, preceded by notice (see midTurnNotice) when it
// is not "".
func firstPrompt(bootstrap string, resume bool, recent, burst, notice string) string {
	out := bootstrap + "\n\n---"
	if resume {
		out += "\n\n" + handoff.ResumePrompt
	}
	if recent != "" {
		out += "\n\n" + recent
	}
	if burst != "" {
		if notice != "" {
			out += "\n\n" + notice
		}
		out += "\n\nIncoming Sharkfin message burst:\n" + burst
	}
	return out
}

// midTurnNotice tells a fresh session that the messages in burst arrived
// while the previous turn still ran: that turn may have read them in the
// channel history and answered them already. "" unless midTurn.
func midTurnNotice(midTurn bool, burst string) string {
	if !midTurn || burst == "" {
		return ""
	}
	where := "the recent channel history"
	if channels := burstChannels(burst); len(channels) > 0 {
		where = "the recent history of " + strings.Join(channels, ", ")
	}
	return "Note: the message(s) below arrived while the previous turn was still running, " +
		"which may already have read and handled them. Before acting or replying, check " +
		where + " for replies you already posted during that turn, and do not repeat them."
}

// burstChannels returns the channels named by the "[#<channel>#<seq>]" and
// "[dm:<channel>#<seq>]" line prefixes of burst, deduplicated, in order of
// appearance. Direct message channels keep their "dm:" prefix.
func burstChannels(burst string) []string {
	var out []string
	for line := range strings.Lines(burst) {
		head, ok := strings.CutPrefix(line, "[")
		if !ok {
			continue
		}
		head, _, ok = strings.Cut(head, "]")
		if !ok {
			continue
		}
		var channel string
		switch {
		case strings.HasPrefix(head, "#"):
			channel = head[1:]
		case strings.HasPrefix(head, "dm:"):
			channel = head[len("dm:"):]
		default:
			continue
		}
		i := strings.LastIndex(channel, "#")
		if i <= 0 || !isDigits(channel[i+1:]) {
			continue
		}
		name := channel[:i]
		if strings.HasPrefix(head, "#") {
			name = "#" + name
		} else {
			name = "dm:" + name
		}
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// workerAuthor is the git author of a worker. If the VM has none (no
// GIT_AUTHOR_*/GIT_COMMITTER_* variable and no user.name/user.email that git
// reads in cfg.Workspace), its Env makes the agent commit as cfg.AgentName
// (ADJUTANT_AGENT_NAME, such as "pylon-dev"), never as the Hive display name
// (such as "Pylon Dev"), so that the first commit does not fail.
func workerAuthor(ctx context.Context, cfg config.Config, gitEnv []string) gitauthor.Author {
	a := gitauthor.Resolve(ctx, cfg.Workspace, cfg.AgentName, append(os.Environ(), gitEnv...))
	if len(a.Env) > 0 {
		log.Printf("adjutant-acp: worker: no git author configured; committing as %s <%s>", a.Name, a.Email)
	}
	return a
}

// workerSession abstracts the ACP session closures used by runWorker.
type workerSession struct {
	trace     *sessionTrace
	hookAgent promptDoneAgent // the prompt_done hook's agent slug, display name and ID
	bootstrap func() string
	signIn    *signInWait
	rotation  *signInRotation
	record    *workrecord.Recorder
	author    gitauthor.Author // the workspace commits are made as
	// resumed waits while a hold or pause keeps admission closed (holdWait).
	resumed func(context.Context) error
	live    func() bool // there is a session
	ensure  func() error
	close   func()
	prompt  func(ctx context.Context, text string, idle time.Duration) error
	// client returns the live client, or nil without a session.
	client func() *acpclient.Client
	// follow waits for the end of a turn the agent started by itself.
	follow func(ctx context.Context, idle time.Duration) (acpclient.SelfTurn, error)
	// creds remembers the shared credentials copied for the worker.
	creds *auth.SyncTracker
	// handIn receives the gate that holds the hand-in for Sharkfin messages
	// (nil: none is kept).
	handIn *atomic.Pointer[watch.HandInGate]
	// reporter returns the sender of the hand-in report (nil: none).
	reporter func() *handinreport.Sender
}

// handInSocket is the unix socket the Bash guard hook asks the worker's
// HandInGate on. The hook is a tool, so the socket is in toolHelperDir.
func handInSocket(cfg config.Config) string {
	return filepath.Join(toolHelperDir(cfg.StateDir), watch.HandInSocketFile)
}

// handInPeer is who may ask there: the tool user in a split-UID run.
func handInPeer() watch.HandInPeer {
	if splitToolDir() {
		return watch.ToolHandInPeer(spawn.ToolUID)
	}
	return watch.OwnHandInPeer()
}

// runWorker executes the single assigned Flow work item and returns the
// process exit code: 0 once the item was handed in, or on SIGTERM/SIGINT
// teardown (Flow's teardown_worker stops the VM right after the hand-in),
// worker.ExitSignIn if the sign-in is refused or missing, and 1 on any other
// failure. An agent that ends its turn before that is told to go on, in the
// same session, up to maxWorkerReprompts times.
func runWorker(ctx context.Context, cfg config.Config, agentName string, s workerSession) int {
	record := s.record
	hookAgent := s.hookAgent
	// A stop signal before the hand-in saves the work that is left, once the
	// turn has ended, on a context of its own (shutdown). The rest of it is set
	// once the item is known.
	saver := &stopSaver{Timeout: cfg.StopSaveTimeout, NoGit: cfg.FlowTemplate.NoGit}
	saver.Pending = func() bool { return wrapup.Pending(context.Background(), cfg.Workspace, "", nil) }
	// Flow stops the worker right after the hand-in, usually in the middle of a
	// turn. Everything after the signal can take longer than the time that is
	// left, so the record waits only for the stop save, and at most its grace.
	defer context.AfterFunc(ctx, func() {
		if grace := saver.Grace(); grace > 0 {
			time.AfterFunc(grace, record.Finish)
			return
		}
		record.Finish()
	})()
	// exit prints the record first, so that the reason is the last log line.
	exit := func(code int, format string, args ...any) int {
		record.Finish()
		log.Printf("adjutant-acp: worker: "+format, args...)
		return code
	}

	// Mentions of the worker's Sharkfin identity and its direct messages wait
	// for the end of each turn. The follower ends with the worker.
	follower := startWorkerFollower(ctx, cfg)
	defer follower.Stop()
	// While messages wait, the hand-in is refused with them, so that the agent
	// answers them before Flow stops the worker.
	var reporter *handinreport.Sender
	if s.reporter != nil {
		reporter = s.reporter()
	}
	// report delivers the hand-in report once per hand-in; label says which.
	report := func(label string) {
		if reporter == nil {
			return
		}
		if how := reporter.Deliver(ctx, record.Report(label)); how != "" {
			log.Printf("adjutant-acp: worker: delivered the hand-in report (%s)", how)
		}
	}
	// handInLabel names the report of a hand-in by the agent.
	var handInLabel atomic.Value
	handInLabel.Store("Hand-in report")
	var allowed func()
	if reporter != nil {
		allowed = func() { report(handInLabel.Load().(string)) }
	}
	gate := watch.NewLatchedHandInGate(follower, holdGate.Refusal, func(format string, args ...any) {
		log.Printf("adjutant-acp: worker: "+format, args...)
	}, allowed)
	if s.handIn != nil {
		s.handIn.Store(gate)
	}
	if gate != nil {
		stop, err := watch.ServeHandInGate(ctx, handInSocket(cfg), gate, handInPeer())
		if err != nil {
			log.Printf("adjutant-acp: worker: cannot serve the hand-in socket, so the Bash hook cannot hold the hand-in for Sharkfin messages: %v", err)
		} else {
			defer stop()
		}
	}
	// messages are the waiting messages that no turn has taken yet.
	messages := ""
	takeMessages := func(handedIn bool) string {
		msgs, dropped := follower.Take()
		if text := watch.FormatMessages(follower.Identity(), follower.WorkItemID(), msgs, dropped, handedIn); text != "" {
			log.Printf("adjutant-acp: worker: giving the agent %d Sharkfin message(s)", len(msgs))
			messages = strings.TrimSpace(messages + "\n\n" + text)
		}
		return messages
	}

	flowOpts := worker.Options{
		FlowBin:    cfg.FlowBin,
		WorkItemID: cfg.FlowWorkItemID,
		InstanceID: cfg.FlowInstanceID,
		Attempts:   cfg.FlowRetryAttempts,
		Interval:   cfg.FlowRetryInterval,
		Logf: func(format string, args ...any) {
			log.Printf("adjutant-acp: worker: "+format, args...)
		},
	}
	wc, err := worker.FetchContext(ctx, flowOpts)
	if err != nil {
		if ctx.Err() != nil {
			return exit(0, "shutdown signal received before start; exiting")
		}
		return exit(1, "fetch work item %s failed: %v", cfg.FlowWorkItemID, err)
	}
	traceStarted := false
	itemID, startStep := wc.Item.ID, wc.Item.CurrentStepID
	flowOpts.WorkItemID = itemID
	tpl := cfg.FlowTemplate
	wc.Template = tpl
	wc.Attachments, wc.AttachmentsUnavailable = itemAttachments(ctx, itemID, func(format string, args ...any) {
		log.Printf("adjutant-acp: worker: "+format, args...)
	})
	itemPrompt := worker.FormatPrompt(wc)
	cfg.WorkerTimeout = itemTimeout(cfg.WorkerTimeout, wc.Item, time.Now(), func(format string, args ...any) {
		log.Printf("adjutant-acp: worker: "+format, args...)
	})
	log.Printf("adjutant-acp: worker: executing work item %s (instance=%s, step=%s, timeout=%s)", itemID, wc.Item.InstanceID, startStep, wrapup.LimitText(cfg.WorkerTimeout))
	if follower != nil {
		itemPrompt = watch.FollowerNote(follower.Identity()) + "\n\n" + itemPrompt
	}

	itemBranch, _ := wc.Item.Fields["combine_branch"].(string)
	saver.HandedIn = func(ctx context.Context) (bool, error) {
		step, err := worker.CurrentStep(ctx, flowOpts)
		return err == nil && tpl.HandedIn(startStep, step), err
	}
	saver.Prepare = s.close // the agent must not change the workspace while it is saved
	saver.Save = func(ctx context.Context, timeout time.Duration) wrapup.Result {
		return wrapup.Save(ctx, wrapup.Options{Stop: true, Timeout: timeout, Dir: cfg.Workspace, ItemID: itemID, Branch: itemBranch, Secret: record.Secret, Name: s.author.Name, Email: s.author.Email})
	}
	saver.Note = func(line string) {
		log.Printf("adjutant-acp: worker: %s", record.Filter(line))
		record.Note(line)
	}
	saver.Logf = func(format string, args ...any) {
		log.Printf("adjutant-acp: worker: "+format, args...)
	}
	saver.Receipt = receiptWriter(cfg.CheckpointReceiptFile, itemID, record.Filter, saver.Logf)
	shutdown := func() int {
		saver.Run()
		return exit(0, "stopped by a shutdown signal (normal after a hand-in); work item %s", itemID)
	}

	// timeUp ends a worker at its time limit. Unless ADJUTANT_WORKER_WRAPUP is
	// 0, the agent first has one more turn to save its work, if its session is
	// still usable, and then the runner saves what is left.
	timeUp := func(usable bool) int {
		timedOut := func() int {
			return exit(1, "worker timeout (%s) exceeded; work item %s was NOT handed in", cfg.WorkerTimeout, itemID)
		}
		if cfg.WorkerWrapup <= 0 {
			if !tpl.NoGit {
				record.Note(wrapup.SaveOff)
			}
			report("Timeout report: the worker timed out and the item was NOT handed in")
			record.Finish() // this is the end, and closing the session can take a while
			s.close()
			return timedOut()
		}
		handInLabel.Store("Wrap-up hand-in report (handed in in the last turn after the worker timeout)")
		if usable {
			log.Printf("adjutant-acp: worker: worker timeout (%s) reached; giving the agent a last turn of at most %s to save its work", cfg.WorkerTimeout, cfg.WorkerWrapup)
			wrapCtx, cancelWrap := context.WithTimeout(ctx, cfg.WorkerWrapup)
			started := time.Now()
			record.TurnStarted()
			text := wrapup.Prompt
			if tpl.NoGit {
				text = wrapup.PromptNoGit
			}
			err := s.prompt(wrapCtx, text, cfg.IdleTurnTimeout)
			record.TurnEnded(err == nil)
			runPromptDone(ctx, cfg, agentName, hookAgent, time.Since(started), workerTurnStatus(ctx, wrapCtx, err), err)
			cancelWrap()
			if ctx.Err() != nil {
				return shutdown()
			}
			if err != nil {
				log.Printf("adjutant-acp: worker: the last turn did not end by itself: %s", record.Filter(err.Error()))
			}
		} else {
			log.Printf("adjutant-acp: worker: worker timeout (%s) reached; the agent did not stop its turn, so it gets no last turn", cfg.WorkerTimeout)
		}
		s.close() // the agent must not change the workspace while it is saved
		if ctx.Err() != nil {
			return shutdown()
		}
		if tpl.NoGit {
			report("Timeout report: the worker timed out and the item was NOT handed in")
			return timedOut() // the runner cannot deliver for the agent
		}
		res := wrapup.Save(ctx, wrapup.Options{Dir: cfg.Workspace, ItemID: itemID, Branch: itemBranch, Secret: record.Secret, Name: s.author.Name, Email: s.author.Email})
		if ctx.Err() != nil {
			return shutdown()
		}
		line := res.RecordLine()
		log.Printf("adjutant-acp: worker: %s", record.Filter(line))
		record.Note(line)
		report("Timeout report: the worker timed out and the item was NOT handed in")
		return timedOut()
	}

	// resync gets the shared credentials again before the one retry. It returns
	// false on shutdown.
	resync := func() bool {
		reSynced, err := syncWorkerCredentials(cfg, s.creds)
		if err != nil {
			log.Printf("adjutant-acp: worker: retry credential sync failed: %v", err)
		} else if !reSynced {
			select {
			case <-ctx.Done():
				return false
			case <-time.After(2 * time.Second):
			}
			_, _ = syncWorkerCredentials(cfg, s.creds)
		}
		return true
	}

	// One time limit for the whole worker, however many turns it takes, or none.
	// The agent is warned before the limit. A turn that is still running then
	// is cancelled, and the session is prompted again with the warning.
	limits := startLimits(ctx, cfg.WorkerTimeout)
	defer limits.Cancel()
	workCtx, warnCtx, warner := limits.Work, limits.Warn, limits.Warner
	warner.NoGit = tpl.NoGit
	if deadline := warner.Deadline(); !deadline.IsZero() {
		itemPrompt = strings.TrimRight(itemPrompt, "\n") + "\n\n" + wrapup.DeadlineNote(deadline)
	}
	turnCtx := func() context.Context {
		if warner.Sent() {
			return workCtx
		}
		return warnCtx
	}
	// warnDue tells that a turn or a wait ended because the warning is due.
	warnDue := func() bool { return !warner.Sent() && workCtx.Err() == nil && warnCtx.Err() != nil }

	// answerMessages gives the agent the waiting messages in turns of their
	// own before the worker exits, checking for new ones after each turn, for
	// at most maxMessageRounds turns and within the worker timeout.
	answerMessages := func() {
		for round := 1; ; round++ {
			text := takeMessages(true)
			if text == "" {
				return
			}
			if round > maxMessageRounds || workCtx.Err() != nil {
				log.Printf("adjutant-acp: worker: exiting with Sharkfin messages the agent did not get (after %d turn(s) for them)", round-1)
				return
			}
			log.Printf("adjutant-acp: worker: giving the agent a turn to answer its Sharkfin messages before exiting (%d/%d)", round, maxMessageRounds)
			started := time.Now()
			record.TurnStarted()
			err := s.prompt(workCtx, text, cfg.IdleTurnTimeout)
			record.TurnEnded(err == nil)
			runPromptDone(ctx, cfg, agentName, hookAgent, time.Since(started), workerTurnStatus(ctx, workCtx, err), err)
			if !sessionKept(err) || ctx.Err() != nil {
				if ctx.Err() == nil {
					log.Printf("adjutant-acp: worker: the turn for Sharkfin messages failed: %s", record.Filter(err.Error()))
				}
				return
			}
			messages = ""
		}
	}

	reminder := ""       // why the agent is prompted again
	reprompts := 0       // reminders sent
	newSession := true   // the session does not know the work item yet
	credRetried := false // since the last reminder
	for {
		// A pause: the turn starts after it, or not at all if the time is up.
		if err := s.resumed(workCtx); err != nil {
			switch {
			case ctx.Err() != nil:
				return shutdown()
			case workCtx.Err() != nil:
				return timeUp(false)
			case !errors.Is(err, hold.ErrResumed):
				return exit(1, "session start failed: %s", record.Filter(err.Error()))
			}
		}
		newSession = newSession || !s.live()
		if err := s.ensure(); err != nil {
			if ctx.Err() != nil {
				return shutdown()
			}
			if startStopped(err) {
				s.close()
				newSession = true
				continue // paused since: wait again
			}
			if errors.Is(err, drain.ErrNoSignIn) {
				// Copilot reads its token directly at session start, not via sync.
				if s.signIn.next(ctx) {
					continue
				}
				if ctx.Err() != nil {
					return shutdown()
				}
				return exitNoSignIn(record, cfg)
			}
			if errors.Is(err, auth.ErrNoCredentials) {
				log.Printf("adjutant-acp: worker: session start failed (waiting at most %s for the sign-in): %v", s.signIn.left, err)
				err = s.signIn.sync(ctx, cfg, s.creds)
				if ctx.Err() != nil {
					return shutdown()
				}
				if errors.Is(err, auth.ErrNoCredentials) {
					return exitNoSignIn(record, cfg)
				}
				continue // any other error comes back
			}
			if startFailureReason(err) == drain.ReasonProviderLimit {
				record.Finish() // this is the end, and closing the session can take a while
				s.close()
				return exitLimitReached(record, cfg, err)
			}
			if startFailureReason(err) == drain.ReasonSignIn {
				if s.rotation.waits(cfg) {
					if s.rotation.next(workCtx, cfg) {
						continue
					}
					if ctx.Err() != nil {
						return shutdown()
					}
					return exitSignInRefused(record, cfg, err)
				}
				if credRetried || !hasSharedCredentials(cfg) {
					return exitSignInRefused(record, cfg, err)
				}
				credRetried = true
				log.Printf("adjutant-acp: worker: session start refused with shared credentials (re-syncing and retrying once): %s", healthDetail(cfg, err))
				if !resync() {
					return shutdown()
				}
				continue
			}
			return exit(1, "session start failed: %s", record.Filter(err.Error()))
		}

		if s.trace != nil && !traceStarted {
			// The configured selection may have been rejected. Only record what the session reported.
			model := ""
			if c := s.client(); c != nil {
				model = c.Model()
			}
			s.trace.sink.Start("acp", cfg.Provider, model, wc.Item.Title+"\n"+wc.Item.Description)
			traceStarted = true
		}
		promptText := strings.TrimSpace(takeMessages(false) + "\n\n" + reminder)
		if newSession {
			promptText = strings.TrimSpace(s.bootstrap() + "\n\n---\n\n" + itemPrompt + "\n\n" + promptText)
		}
		promptText = warner.Add(promptText)
		started := time.Now()
		record.TurnStarted()
		err := s.prompt(turnCtx(), promptText, cfg.IdleTurnTimeout)
		record.TurnEnded(err == nil)
		if sessionKept(err) && !stoppedByHive(err) {
			messages = "" // the agent has them; else they go with the next prompt
		}
		// Flush usage after every turn, including on SIGTERM (hook is detached from ctx).
		runPromptDone(ctx, cfg, agentName, hookAgent, time.Since(started), workerTurnStatus(ctx, workCtx, err), err)
		newSession = false

		step := ""
		for {
			if ctx.Err() != nil {
				return shutdown()
			}
			var stepErr error
			step, stepErr = worker.CurrentStep(ctx, flowOpts)
			if ctx.Err() != nil {
				return shutdown()
			}
			if stepErr == nil && tpl.HandedIn(startStep, step) {
				if err == nil {
					s.trace.finish()
				}
				if sessionKept(err) {
					answerMessages()
					if ctx.Err() != nil {
						return shutdown()
					}
				}
				return exit(0, "work item %s handed in (step %s -> %s); exiting", itemID, startStep, step)
			}
			if err != nil {
				break
			}
			if stepErr != nil {
				return exit(1, "cannot tell whether work item %s was handed in; exiting with an error: %v", itemID, stepErr)
			}
			if n := len(s.client().BackgroundTasks()); n > 0 {
				log.Printf("adjutant-acp: worker: turn ended with %d background task(s) running; waiting for them (at most %s)", n, cfg.WorkerTaskWait)
			}
			if !awaitSelfTurn(turnCtx(), s.client(), cfg.WorkerTaskWait) {
				if workCtx.Err() != nil || warnDue() {
					err = errStoppedWaiting
				}
				break
			}
			var turn acpclient.SelfTurn
			turn, err = s.follow(turnCtx(), cfg.IdleTurnTimeout)
			if errors.Is(err, hold.ErrLatched) {
				err = nil // paused since: the turn is stopped while the worker waits
				break
			}
			record.TurnEnded(err == nil && !turn.Failed)
			status := workerTurnStatus(ctx, workCtx, err)
			if err == nil && turn.Failed {
				status = hook.StatusError
			}
			runPromptDone(ctx, cfg, agentName, hookAgent, turn.Ended.Sub(turn.Started), status, err)
		}
		if ctx.Err() != nil {
			return shutdown()
		}
		if stoppedByHive(err) {
			s.close()
			newSession = true
			if workCtx.Err() != nil {
				return timeUp(false)
			}
			log.Printf("adjutant-acp: worker: turn cancelled by an emergency stop; starting again once agents are resumed")
			reminder = emergencyStopNotice
			continue
		}
		// Not handed in, and no retry helps: Flow can give the work item to a
		// worker on another account.
		if err != nil && failureReason(err, drain.ReasonPromptFailed) == drain.ReasonProviderLimit {
			record.Finish() // this is the end, and closing the session can take a while
			s.close()
			return exitLimitReached(record, cfg, err)
		}

		if err != nil && warnDue() {
			// Not a reminder: the agent did not end its turn.
			log.Printf("adjutant-acp: worker: 80%% of the worker timeout (%s) passed; stopping the turn to warn the agent", cfg.WorkerTimeout)
			if !sessionKept(err) {
				s.close()
				newSession = true
			}
			reminder = ""
			continue
		}
		// The agent may save its work in one more turn.
		if workCtx.Err() != nil && !errors.Is(err, acpclient.ErrIdleTimeout) {
			return timeUp(sessionKept(err))
		}

		if err == nil {
			if reprompts == maxWorkerReprompts {
				answerMessages()
				if ctx.Err() != nil {
					return shutdown()
				}
				return exit(1, "work item %s was NOT handed in: still at step %s after %d reminders; exiting with an error", itemID, step, reprompts)
			}
			reprompts++
			credRetried = false
			s.rotation.turnCompleted()
			reminder = tpl.ContinuePrompt(itemID, step, reprompts, maxWorkerReprompts, runningTasks(s.client()))
			log.Printf("adjutant-acp: worker: turn ended but work item %s is still at step %s; prompting the agent to continue (%d/%d)", itemID, step, reprompts, maxWorkerReprompts)
			continue
		}

		if s.rotation.waits(cfg) && failureReason(err, drain.ReasonPromptFailed) == drain.ReasonSignIn {
			if s.rotation.spent() {
				record.Finish() // this is the end, and closing the session can take a while
			}
			s.close()
			newSession = true
			if s.rotation.next(workCtx, cfg) {
				continue
			}
			if ctx.Err() != nil {
				return shutdown()
			}
			return exitSignInRefused(record, cfg, err)
		}
		if errors.Is(err, acpclient.ErrIdleTimeout) || credRetried || !retrySharedPrompt(cfg, err) {
			record.Finish() // this is the end, and closing the session can take a while
		}
		s.close()
		newSession = true
		if errors.Is(err, acpclient.ErrIdleTimeout) {
			return exit(1, "turn idle timeout (%s); work item %s was NOT handed in: %s", cfg.IdleTurnTimeout, itemID, record.Filter(err.Error()))
		}
		if credRetried || !retrySharedPrompt(cfg, err) {
			if failureReason(err, drain.ReasonPromptFailed) == drain.ReasonSignIn {
				return exitSignInRefused(record, cfg, err)
			}
			return exit(1, "prompt failed; work item %s was NOT handed in: %s", itemID, record.Filter(err.Error()))
		}
		credRetried = true
		log.Printf("adjutant-acp: worker: prompt error with shared credentials (re-syncing and retrying once): %s", record.Filter(err.Error()))
		if !resync() {
			return shutdown()
		}
	}
}

// maxMessageRounds bounds the turns a worker gets to answer Sharkfin messages
// after its work item turn, before it exits.
const maxMessageRounds = 5

// startWorkerFollower starts following the Sharkfin messages for the worker's
// own identity, the one its sharkfin CLI uses. Without one, it logs that and
// returns nil. It never uses the role handle (ADJUTANT_SHARKFIN_HANDLE).
func startWorkerFollower(ctx context.Context, cfg config.Config) *watch.Follower {
	// The agent runs its sharkfin CLI in the workspace: look there first, so
	// that the follower listens as the identity the agent sends as.
	cwd, _ := os.Getwd()
	identity, source := watch.WorkerIdentity(os.Getenv, cfg.Workspace, cwd)
	if identity == "" {
		log.Printf("adjutant-acp: worker: no Sharkfin identity found (SHARKFIN_IDENTITY, .sharkfin/config.yaml, SHARKFIN_CLIENT_CERT); Sharkfin mentions are not followed")
		return nil
	}
	log.Printf("adjutant-acp: worker: following Sharkfin mentions of @%s and direct messages (identity from %s)", identity, source)
	return watch.StartFollower(ctx, watch.FollowerOptions{
		SharkfinBin: cfg.SharkfinBin,
		Identity:    identity,
		Dir:         cfg.Workspace,
		WorkItemID:  cfg.FlowWorkItemID,
		Logf: func(format string, args ...any) {
			log.Printf("adjutant-acp: worker: "+format, args...)
		},
	})
}

// workerProfileKind names the profile a worker started with in its log lines.
func workerProfileKind(dispatch *config.Profile) string {
	if dispatch != nil {
		return "dispatch profile"
	}
	return "Hive profile"
}

// exitSignInRefused ends a worker whose sign-in or API key the provider
// refused with err. The last log line has no provider output.
func exitSignInRefused(record *workrecord.Recorder, cfg config.Config, err error) int {
	record.Finish()
	log.Printf("adjutant-acp: worker: the provider answered: %s", record.Filter(healthDetail(cfg, err)))
	log.Printf("adjutant-acp: worker: the provider rejected the sign-in or API key; work item %s was NOT handed in; exiting with code %d", cfg.FlowWorkItemID, worker.ExitSignIn)
	return worker.ExitSignIn
}

// exitLimitReached ends a worker whose provider answered err, a used-up rate
// limit, quota or capacity. The last log line has no provider output.
func exitLimitReached(record *workrecord.Recorder, cfg config.Config, err error) int {
	record.Finish()
	log.Printf("adjutant-acp: worker: the provider answered: %s", record.Filter(healthDetail(cfg, err)))
	log.Printf("adjutant-acp: worker: the provider's rate limit or quota is used up; work item %s was NOT handed in; exiting with code %d", cfg.FlowWorkItemID, worker.ExitLimitReached)
	return worker.ExitLimitReached
}

// exitNoSignIn ends a worker whose sign-in is missing.
func exitNoSignIn(record *workrecord.Recorder, cfg config.Config) int {
	record.Finish()
	log.Printf("adjutant-acp: worker: the sign-in is missing; work item %s was NOT handed in; exiting with code %d", cfg.FlowWorkItemID, worker.ExitSignIn)
	return worker.ExitSignIn
}

// senderMetadataPath returns the sender metadata file of the agent, or "".
// Workers and persistent agents both get it.
func senderMetadataPath(cfg config.Config) string {
	if cfg.StateDir == "" {
		return ""
	}
	return filepath.Join(toolHelperDir(cfg.StateDir), watch.SenderMetadataFile)
}

// profileIdentity is the account and profile revision of one session,
// captured when it starts and never rebuilt from a later reload.
type profileIdentity struct {
	account  string // Hive account name, never a credential; "" = unknown
	revision int64  // applied Hive profile revision; 0 = unknown
}

// sessionIdentity returns the account in use and the profile revision of cfg.
// The account of the applied profile comes first (for a worker, the dispatch
// profile replaces the Hive one), then its Allot account, then ALLOT_ACCOUNT.
// The revision comes only from a Hive profile: dispatch profiles have none.
func sessionIdentity(cfg config.Config, getenv func(string) string) profileIdentity {
	who := profileIdentity{account: strings.TrimSpace(cfg.Account)}
	if who.account == "" {
		who.account = strings.TrimSpace(cfg.AllotAccount)
	}
	if who.account == "" {
		who.account = strings.TrimSpace(getenv("ALLOT_ACCOUNT"))
	}
	if cfg.FromProfile && !cfg.Dispatched && cfg.ProfileRevision > 0 {
		who.revision = cfg.ProfileRevision
	}
	return who
}

// holdTarget is this run's Flow hold target, read once at startup by
// readHoldTarget; "" leaves it out of the metadata. It never changes during a
// run and is a runner input only, never passed on to the agent.
var holdTarget string

// readHoldTarget returns FLOW_HOLD_TARGET if it is a valid hold target, else
// "". The runner never builds a target (or puts an attempt, VM or spawn ID)
// of its own.
func readHoldTarget(getenv func(string) string) string {
	return watch.HoldTarget(getenv(holdclient.EnvTarget))
}

// agentMetadata describes the live session of client, or only this runner if
// client is nil. who is the account and revision of the profile (applied or
// dispatch) that started the session.
func agentMetadata(client *acpclient.Client, harness, provider string, who profileIdentity) watch.Metadata {
	m := watch.Metadata{Runtime: config.RuntimeName, AdjutantVersion: adjutantVersion(), HoldTarget: holdTarget}
	if client != nil {
		m.Harness = harness
		m.HarnessVersion = client.AgentVersion()
		requested, model, reported := client.ModelIdentity()
		m.RequestedModel = requested
		if reported {
			m.Model = model
			m.ResolvedModel = watch.VersionedModel(m.Model)
		}
		m.Provider = provider
		m.Account, m.ProfileRevision = who.account, who.revision
	}
	return m
}

// acpTurnStatus maps a PromptWithIdle outcome to ADJUTANT_TURN_STATUS.
func acpTurnStatus(ctx context.Context, err error, preempted bool) string {
	switch {
	case err == nil:
		return hook.StatusOK
	case ctx.Err() != nil, preempted, errors.Is(err, acpclient.ErrPromptCancelled), errors.Is(err, hold.ErrInterrupted):
		return hook.StatusCancelled
	case errors.Is(err, acpclient.ErrIdleTimeout), errors.Is(err, context.DeadlineExceeded):
		return hook.StatusTimeout
	default:
		return hook.StatusError
	}
}

// promptDoneAgent is the agent identity exported to the prompt_done hook.
type promptDoneAgent struct {
	// Slug is ADJUTANT_AGENT_NAME: the agent's slug/identity, never Hive's
	// display name.
	Slug string
	// DisplayName is ADJUTANT_AGENT_DISPLAY_NAME: Hive's agent display name
	// ("" standalone or when Hive has none).
	DisplayName string
	// ID is ADJUTANT_AGENT_ID: Hive's stable agent ID ("" standalone or when
	// Hive has none; never a name).
	ID string
}

// resolvePromptDoneAgent picks the prompt_done hook's agent slug: an explicit
// ADJUTANT_AGENT_NAME, else Hive's agent ID, else cfg.AgentName (the default);
// Hive's display name goes in DisplayName and its agent ID in ID.
func resolvePromptDoneAgent(cfg config.Config, prov hive.ProvisioningResponse) promptDoneAgent {
	a := promptDoneAgent{Slug: cfg.AgentName, DisplayName: strings.TrimSpace(prov.Agent.Name), ID: strings.TrimSpace(prov.Agent.ID)}
	if !cfg.AgentNameSet && a.ID != "" {
		a.Slug = a.ID
	}
	return a
}

// promptDoneMeta builds the non-secret prompt_done metadata for cfg's ACP mode.
func promptDoneMeta(cfg config.Config, agent promptDoneAgent, dur time.Duration, status string) hook.Meta {
	meta := hook.Meta{
		AgentName:        agent.Slug,
		AgentDisplayName: agent.DisplayName,
		AgentID:          agent.ID,
		Runtime:          "acp",
		ACPMode:          cfg.ACPMode,
		StateDir:         agentStateDir(cfg),
		Workspace:        cfg.Workspace,
		Account:          cfg.Account,
		Provider:         cfg.Provider,
		Model:            cfg.Model,
		AllotAccount:     cfg.AllotAccount,
		AllotProvider:    cfg.AllotProvider,
		SingleRun:        cfg.SingleRun,
		Status:           status,
		Duration:         dur,
	}
	if s := turnSession.Load(); meta.Model == "" && s != nil {
		meta.Model = s.model // what the agent chose by itself
	}
	switch {
	case cfg.ACPMode == "claude" || cfg.ACPMode == "claude-agent-acp":
		meta.ClaudeConfigDir = cfg.ClaudeConfigDir
	case cfg.ACPMode == "agy":
		meta.GeminiDir = cfg.GeminiDir
	case cfg.ACPMode == config.HarnessCopilot:
		meta.CopilotHome = cfg.CopilotConfigDir
	case cfg.ACPMode == config.HarnessGrok:
		meta.GrokHome = cfg.GrokConfigDir
	}
	return meta
}

// runPromptDone invokes the bounded, fail-open prompt_done hook (no-op when
// ADJUTANT_PROMPT_DONE_HOOK resolves to "").
//
// It also emits the turn.finished webhook (fail-open, never blocks); turnErr,
// if given, is the turn's error, reported redacted.
//
// agentName is the name reported in the webhook; agent is the hook's slug,
// display name and ID (see resolvePromptDoneAgent).
func runPromptDone(ctx context.Context, cfg config.Config, agentName string, agent promptDoneAgent, dur time.Duration, status string, turnErr ...error) hook.Result {
	emitTurnFinished(cfg, agentName, dur, status, errors.Join(turnErr...))
	return hook.RunPromptDone(ctx, hook.Config{
		Hook:      cfg.PromptDoneHook,
		Args:      cfg.PromptDoneArgs,
		Timeout:   cfg.PromptDoneTimeout,
		Workspace: cfg.Workspace,
	}, promptDoneMeta(cfg, agent, dur, status), func(format string, args ...any) {
		log.Printf("adjutant-acp: "+format, args...)
	})
}

func retrySharedPrompt(cfg config.Config, err error) bool {
	return hasSharedCredentials(cfg) && (cfg.Harness() != config.HarnessCopilot || failureReason(err, "") == drain.ReasonSignIn)
}

func hasSharedCredentials(cfg config.Config) bool {
	if cfg.Harness() == config.HarnessCopilot {
		return cfg.FromProfile && cfg.CopilotGitHubTokenFile != ""
	}
	if (cfg.ACPMode == "claude" || cfg.ACPMode == "claude-agent-acp") && cfg.ClaudeCredentialsFile != "" && cfg.AnthropicAPIKey == "" {
		return true
	}
	if cfg.ACPMode == config.HarnessGrok {
		return cfg.GrokAuthFile != ""
	}
	return cfg.ACPMode == "agy" && cfg.GeminiTokenFile != ""
}

func runAuthKeeper(ctx context.Context, cfg config.Config) int {
	if cfg.AuthKeeperShareDir != "" {
		return runSignInKeeper(ctx, cfg)
	}
	claudePrivate := filepath.Join(cfg.ClaudeConfigDir, ".credentials.json")
	claudeBin := cfg.ClaudeCodeExecutable
	if claudeBin == "" {
		candidate := filepath.Join(cfg.ToolsDir, "bin", "claude")
		if info, statErr := os.Stat(candidate); statErr == nil && !info.IsDir() {
			claudeBin = candidate
		} else {
			claudeBin = "claude"
		}
	}

	k, err := auth.NewKeeper(auth.KeeperConfig{
		Interval:       cfg.AuthKeeperInterval,
		RefreshLead:    cfg.AuthKeeperRefreshLead,
		RefreshTimeout: cfg.AuthKeeperRefreshTimeout,
		OutputMode:     cfg.AuthKeeperOutputMode,
		PrivatePath:    claudePrivate,
		OutputPath:     cfg.AuthKeeperClaudeOut,
		Bin:            claudeBin,
		RefreshArgs:    cfg.AuthKeeperClaudeArgs,
	})
	if err != nil {
		log.Printf("adjutant-acp: auth-keeper configuration error: %v", err)
		return 1
	}

	defer startKeeperModelReports(ctx, cfg)()
	log.Printf("adjutant-acp: starting auth-keeper (bin=%q, interval=%s, refresh_lead=%s, mode=%04o, claude_out=%q)",
		claudeBin, cfg.AuthKeeperInterval, cfg.AuthKeeperRefreshLead, cfg.AuthKeeperOutputMode, cfg.AuthKeeperClaudeOut)
	if err := k.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		log.Printf("adjutant-acp: auth-keeper stopped with error: %v", err)
		return 1
	}
	log.Printf("adjutant-acp: auth-keeper shutting down")
	return 0
}

// syncWorkerCredentials copies the shared credential files of cfg's agent into
// its own config. tracker remembers what was copied, so that an agent that
// rewrites its copy keeps it until the shared file changes; with a nil tracker
// the copy is compared with the shared file instead.
func syncWorkerCredentials(cfg config.Config, tracker *auth.SyncTracker) (bool, error) {
	claudeDst := filepath.Join(cfg.ClaudeConfigDir, ".credentials.json")
	agyDst := cfg.AgyTokenPath()
	syncCopy := func(src, dst, marker string) (bool, error) {
		return tracker.SyncMarked(src, dst, 0o600, filepath.Join(filepath.Dir(dst), marker))
	}
	if cfg.Harness() == config.HarnessGrok && cfg.GrokAuthFile != "" {
		tracker.Forget(claudeDst)
		tracker.Forget(agyDst)
		return syncCopy(cfg.GrokAuthFile, cfg.GrokAuthPath(), grokMarker)
	}
	tracker.Forget(cfg.GrokAuthPath())
	if cfg.Harness() == config.HarnessClaude && cfg.ClaudeCredentialsFile != "" && cfg.AnthropicAPIKey == "" {
		tracker.Forget(agyDst)
		return syncCopy(cfg.ClaudeCredentialsFile, claudeDst, claudeMarker)
	}
	tracker.Forget(claudeDst)
	if cfg.ACPMode == config.HarnessAgy && cfg.GeminiTokenFile != "" {
		return syncCopy(cfg.GeminiTokenFile, agyDst, agyMarker)
	}
	tracker.Forget(agyDst)
	return false, nil
}

func composeBootstrapPrompt(path, agentName string, prov hive.ProvisioningResponse, budget hive.MemoryBudget) string {
	base := loadBootstrapPrompt(path, agentName)
	if prov.MemoryDisabled {
		base = hive.StripMemoryGuidance(base)
	}
	formatted := hive.FormatProvisioning(prov, budget)
	if formatted == "" {
		return base
	}
	return base + "\n\n---\n\n" + formatted
}

func composeWorkerBootstrapPrompt(noGit bool, agentName string, prov hive.ProvisioningResponse, budget hive.MemoryBudget) string {
	text := defaultWorkerBootstrapPrompt
	if noGit {
		text = workerBootstrapPromptNoGit
	}
	base := fmt.Sprintf("Agent identity: %s\n\n%s", agentName, text)
	if formatted := hive.FormatProvisioning(prov, budget); formatted != "" {
		return base + "\n\n---\n\n" + formatted
	}
	return base
}

func loadBootstrapPrompt(path, agentName string) string {
	data, err := os.ReadFile(path)
	if err != nil || strings.TrimSpace(string(data)) == "" {
		return fmt.Sprintf("Agent identity: %s\n\n%s", agentName, defaultBootstrapPrompt)
	}
	return fmt.Sprintf("Agent identity: %s\n\n%s", agentName, strings.TrimSpace(string(data)))
}

// cronHealth reports schedule failures in the agent's health as
// drain.ReasonCronFailed.
func cronHealth(ctl *drain.Controller) func(error) {
	return func(err error) {
		if err != nil {
			ctl.SetCondition(drain.ReasonCronFailed, err.Error())
		} else {
			ctl.ClearCondition(drain.ReasonCronFailed)
		}
	}
}

// websearchCommand starts websearch's provider tool (bx) as a tool child.
func websearchCommand(ctx context.Context, name string, args ...string) *exec.Cmd {
	return spawn.Tool(ctx, name, args, spawn.Options{})
}
