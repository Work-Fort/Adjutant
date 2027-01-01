// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/anthropic"
	"github.com/Work-Fort/Adjutant/native/internal/check"
	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/cron"
	"github.com/Work-Fort/Adjutant/native/internal/device"
	"github.com/Work-Fort/Adjutant/native/internal/drain"
	"github.com/Work-Fort/Adjutant/native/internal/flowclient"
	"github.com/Work-Fort/Adjutant/native/internal/gitauthor"
	"github.com/Work-Fort/Adjutant/native/internal/handinreport"
	"github.com/Work-Fort/Adjutant/native/internal/handoff"
	"github.com/Work-Fort/Adjutant/native/internal/hive"
	"github.com/Work-Fort/Adjutant/native/internal/hold"
	"github.com/Work-Fort/Adjutant/native/internal/holdclient"
	"github.com/Work-Fort/Adjutant/native/internal/hook"
	"github.com/Work-Fort/Adjutant/native/internal/idle"
	"github.com/Work-Fort/Adjutant/native/internal/jobs"
	"github.com/Work-Fort/Adjutant/native/internal/livez"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
	"github.com/Work-Fort/Adjutant/native/internal/loop"
	"github.com/Work-Fort/Adjutant/native/internal/network"
	"github.com/Work-Fort/Adjutant/native/internal/privdrop"
	"github.com/Work-Fort/Adjutant/native/internal/profileboot"
	"github.com/Work-Fort/Adjutant/native/internal/retry"
	"github.com/Work-Fort/Adjutant/native/internal/runtimeswitch"
	"github.com/Work-Fort/Adjutant/native/internal/shell"
	"github.com/Work-Fort/Adjutant/native/internal/skills"
	"github.com/Work-Fort/Adjutant/native/internal/spawn"
	"github.com/Work-Fort/Adjutant/native/internal/toolsock"
	"github.com/Work-Fort/Adjutant/native/internal/toolvm"
	"github.com/Work-Fort/Adjutant/native/internal/usagelog"
	"github.com/Work-Fort/Adjutant/native/internal/watch"
	"github.com/Work-Fort/Adjutant/native/internal/webhook"
	"github.com/Work-Fort/Adjutant/native/internal/websearch"
	"github.com/Work-Fort/Adjutant/native/internal/workspace"
	"github.com/Work-Fort/Adjutant/native/internal/wrapup"
)

const maxPromptFileBytes = 4 << 20

// Clock of the schedules, replaced by tests.
var (
	cronNow     = time.Now
	cronMaxWait = cron.DefaultMaxWait
)

// Waits between retries of kept messages, replaced by tests.
var retryFirstWait, retryMaxWait = retry.FirstWait, retry.MaxWait

// credentialPoll is how often a held turn checks its sign-in file.
const credentialPoll = 5 * time.Second

// The time limit of a worker, replaced by tests.
var startLimits = wrapup.StartLimits

// newResponsesClient builds the responses-loop client; tests replace it, because
// ChatGPT plan usage only accepts an api.openai.com base URL.
var newResponsesClient = llm.NewResponsesClient

const defaultBootstrapPrompt = `You are a WorkFort agent running inside a container environment.
Use your bash tool and installed CLI utilities (such as sharkfin, git, mise, jq, and curl) to inspect context and carry out tasks.
Always reply to Sharkfin messages before starting work, and never print or commit secret keys or credentials.`

const defaultHeadlessBootstrapPrompt = `You are a WorkFort agent running in one-shot headless mode inside a container environment.
Use your bash tool and installed CLI utilities directly in your workspace to carry out and verify the requested task, then return a concise final answer.
Never print or commit secret keys or credentials.`

// defaultWorkerBootstrapPrompt is the same as in adjutant-acp.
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

func main() {
	spawn.RunHelper(os.Args)    // a spawn.Tool helper (view_image reads) exits here
	privdrop.RunHelper(os.Args) // so do the teardown reaper and the old-state reader
	drain.RunHelper(os.Args)    // and the lister of the tool user's credential refs
	usagelog.RunHelper(os.Args) // and the writer of the usage and limit logs
	if code, ok := runtimeswitch.RunTake(os.Args, os.Stdout, os.Stderr); ok {
		os.Exit(code)
	}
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
	if len(os.Args) > 1 && os.Args[1] == jobs.Action {
		os.Exit(jobs.RunCLI(os.Args[2:], os.Getenv, os.Stdout, os.Stderr))
	}
	if len(os.Args) > 1 && os.Args[1] == cron.Action {
		os.Exit(cron.RunCLI(os.Args[2:], os.Getenv, os.Stdout, os.Stderr))
	}
	// `drain` is a pure socket client: it must never drop privileges or migrate
	// state, also when exec'd as root (it finds the runner's socket by itself).
	if len(os.Args) > 1 && os.Args[1] == "drain" {
		os.Exit(drain.RunCLI(os.Args[2:], os.Getenv, os.Stdout, os.Stderr))
	}
	setupIsolation()
	if len(os.Args) > 1 && os.Args[1] == check.Command {
		os.Exit(run(append([]string{"--" + check.Command}, os.Args[2:]...), os.Stdin, os.Stdout))
	}
	if code, handled := drain.Dispatch(os.Args, os.Getenv, os.Stdout, os.Stderr); handled {
		os.Exit(code)
	}
	code := run(os.Args[1:], os.Stdin, os.Stdout)
	teardownIsolation()
	os.Exit(code)
}

func run(args []string, stdin io.Reader, stdout io.Writer) (code int) {
	log.SetFlags(log.LstdFlags | log.LUTC)
	if isolationFailed() {
		return 1
	}
	holdTarget = readHoldTarget(os.Getenv)
	// The handoff writer proof comes from provisioning and stays runner-side:
	// one inherited from the environment is dropped, so that no child (nor
	// any library reading the environment) sees it.
	_ = os.Unsetenv(hive.HandoffContextEnv)

	if len(args) > 0 && args[0] == "models" {
		return runModels(args[1:], stdout)
	}

	fs := flag.NewFlagSet("adjutant-native", flag.ContinueOnError)
	promptFile := fs.String("prompt-file", "", "Run one prompt turn from file path ('-' for stdin) and exit")
	checkFlag := fs.Bool(check.Command, false, "Test the provider with one tiny request, print the result as JSON and exit")
	checkTimeout := fs.Duration("check-timeout", check.DefaultTimeout, "Time limit for --check in total")
	authKeeperFlag := fs.Bool("auth-keeper", false, "Run the ChatGPT plan keeper (sign-in through Hive, renewal, access token file) instead of an agent")
	usageError := func() int {
		if *checkFlag || check.Requested(args) {
			check.Report{Result: check.Failed}.Write(stdout)
		}
		return 2
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return usageError()
	}
	if fs.NArg() > 0 {
		log.Printf("adjutant-native: unexpected positional arguments: %v", fs.Args())
		return usageError()
	}
	// A vsock:// base URL is only for a standalone isolated --prompt-file
	// run: refuse every other mode before anything reaches the network.
	// It reads only the environment, before any file, device or network.
	if err := config.CheckVsockRun(os.Environ(), *promptFile != "" && !*checkFlag && !*authKeeperFlag); err != nil {
		log.Printf("adjutant-native: config error: %v", err)
		return usageError()
	}
	if config.UsesVsock(os.Environ()) {
		return runVsockPrompt(*promptFile, stdin, stdout)
	}
	if *checkFlag {
		if *checkTimeout <= 0 {
			log.Printf("adjutant-native: --check-timeout must be positive")
			return usageError()
		}
		return runCheck(*checkTimeout, stdout)
	}
	if err := network.Setup(); err != nil {
		log.Printf("adjutant-native: network settings: %v", err)
		return 2
	}
	if keeper, err := config.LoadKeeper(os.Getenv); err != nil {
		log.Printf("adjutant-native: auth-keeper configuration error: %v", err)
		return 2
	} else if keeper.Enabled || *authKeeperFlag {
		return runAuthKeeper(keeper)
	}

	var oneShotPrompt string
	if *promptFile != "" {
		var err error
		oneShotPrompt, err = readPromptInput(*promptFile, stdin)
		if err != nil {
			log.Printf("adjutant-native: read prompt-file failed: %v", err)
			return 1
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	logf := func(format string, args ...any) { log.Printf("adjutant-native: "+format, args...) }
	// A Flow hold on this runner's own attempt latches admission shut and
	// cancels the stream, the turn and every tool process; the control loop
	// stays up. A pause of the agent in Hive latches it too (watchHivePause),
	// and cancels only if it is an emergency stop.
	// A hold or pause stored before a restart latches here, before anything is
	// admitted, and stays until Flow releases it or Hive resumes the agent.
	holdGate = hold.New(hold.Options{Logf: logf, Store: holdStore(config.StateDirFromEnv(os.Getenv))})
	holdGate.Restore()
	shell.SetGate(holdGate)
	hold.Follow(ctx, holdGate, os.Getenv, logf, nil)
	workItem := strings.TrimSpace(os.Getenv("FLOW_WORK_ITEM_ID"))
	flowWorker := workItem != ""
	fetchItem := flowWorker && *promptFile == "" // the work item is the prompt
	oneShot := flowWorker || *promptFile != ""
	toolVM, err := toolvm.FromEnv(os.Getenv, holdGate, logf)
	if err != nil {
		log.Printf("adjutant-native: tool VM configuration error: %v", err)
		return 2
	}
	configCode := configExitCode
	booting := true
	if fetchItem {
		configCode = func(error) int { return 2 }
		defer func() {
			// A shutdown during the boot makes one of its steps fail.
			if booting && code != 0 && ctx.Err() != nil {
				logf("worker: shutdown signal received before start; exiting")
				code = 0
			}
		}()
	}

	var live livez.Monitor
	if !oneShot {
		defer livez.Serve(strings.TrimSpace(os.Getenv(livez.AddrEnv)), &live, logf).Close()
	}
	// Phones Nexus lends to the VM: offer them to adb before the agent starts;
	// the bash tool then inherits NEXUS_DEVICE_ADB and NEXUS_DEVICE_SERIAL,
	// but no ANDROID_SERIAL and no NEXUS_DEVICE_BROWSER: they would go stale.
	// Phones lent or taken back later are followed in the background.
	// adb connects a phone only when a command uses it. A persistent runner
	// disconnects it again between turns, a worker when it exits.
	deviceCtl := startDevices(ctx, device.Options{Logf: logf, OnDemand: true})
	defer deviceCtl.Close()

	var (
		cfg  config.Config
		base config.Config // env config before the Hive profile (persistent runners)
		prov hive.ProvisioningResponse

		ctl           *drain.Controller
		beforeDrained func(context.Context) // set once the turn loop exists
		drainServer   *drain.Server
		endBoot       func()                       // unset for one-shot runs
		jobManager    atomic.Pointer[jobs.Manager] // nil until jobs can be started
		cronManager   atomic.Pointer[cron.Manager] // nil until schedules run
	)
	var toolServer *toolsock.Server
	defer func() { drainServer.Close(); toolServer.Close() }()
	// openDrain starts answering `adjutant drain` on the private drain socket
	// and `adjutant bg` / `adjutant cron` on the tool-only socket. It is called
	// again later in case another runner still had a socket.
	openDrain := func() {
		if toolServer == nil {
			srv, err := serveToolSocket(cfg, map[string]toolsock.Handler{
				jobs.Action: func(payload json.RawMessage) (any, error) {
					if m := jobManager.Load(); m != nil {
						return m.Handle(payload)
					}
					return nil, errors.New("the runner is still starting and cannot run background jobs yet")
				},
				cron.Action: func(payload json.RawMessage) (any, error) {
					if m := cronManager.Load(); m != nil {
						return m.Handle(payload)
					}
					if flowclient.Enabled(os.Getenv) {
						return nil, errors.New("Flow keeps the schedules: run `adjutant cron` with FLOW_URL set")
					}
					return nil, errors.New("the runner is still starting and cannot change schedules yet")
				},
			})
			if err != nil {
				log.Printf("adjutant-native: background jobs and schedule changes unavailable: tool socket: %v", err)
			} else {
				toolServer = srv
			}
		}
		if drainServer != nil {
			return
		}
		srv, err := drain.Serve(cfg.DrainSocket, ctl, "", nil)
		if err != nil {
			log.Printf("adjutant-native: drain control unavailable: %v", err)
			return
		}
		drainServer = srv
	}
	var state *watch.StateReporter // nil (does nothing) for one-shot runs without a work item
	defer func() { state.Close() }()
	reportState := func() {
		state = watch.StartStateReporter(watch.StateOptions{
			SharkfinBin: cfg.SharkfinBin,
			WorkItem:    workItem,
			WorkingOnly: flowWorker,
			Logf:        logf,
		})
	}
	// Workers of a project share one Sharkfin identity and can run on different
	// models, so each would put its own model on the messages of the others.
	var metadata *watch.MetadataPublisher // nil (does nothing) for workers and one-shot runs
	asleep.Store(false)                   // set only by this run going to sleep
	defer func() { stopWebhooks(ctl, cfg.Webhook.Timeout) }()
	// Flow's wake stream follows the drain through wakeGate, which keeps wakes
	// coming during a sleep drain so that one cancels the sleep.
	wakeGate := &idle.Gate{}
	if oneShot {
		cfg, prov, code = resolveConfig(ctx, configCode, flowWorker)
		if code == 0 {
			watchHivePause(ctx, cfg, logf)
			webhooks = startWebhooks(cfg, logf)
			setWebhookAgent(cfg.AgentName)
			setWebhookAgentID(prov.Agent.ID)
		}
		if code == 0 && flowWorker {
			reportState()
		}
	} else {
		if cfg, code = loadConfig(configCode); code != 0 {
			return code
		}
		webhooks = startWebhooks(cfg, logf)
		setWebhookAgent(cfg.AgentName)
		setWebhookAgentID("") // until Hive provides it
		ctl = drain.NewController(drain.Options{
			IdleTimeout:   cfg.DrainIdleTimeout,
			AuthShareDir:  cfg.AuthShareDir,
			SecretsDir:    cfg.SecretsDir,
			ExtraScanRefs: extraScanRefs(logf),
			BeforeDrained: func(ctx context.Context) {
				if beforeDrained != nil {
					beforeDrained(ctx)
				}
			},
			BackgroundTasks: func() ([]drain.Task, bool) { return runningJobs(jobManager.Load()) },
			Logf:            logf,
			OnChange: func(ch drain.Change) {
				onStateChange(ch)
				wakeGate.Notify()
			},
		})
		wakeGate.Drain = ctl
		announceStart(ctl)
		live.SetController(ctl)
		openDrain()
		endBoot = ctl.HoldBoot(ctx)
		defer func() {
			// A drained runner does not exit on its own, also if a boot step fails.
			// A hand-over is no failure: the supervisor must see its exit code.
			if booting && code != 0 && code != runtimeswitch.ExitCode && !ctl.WaitRunning(ctx) {
				log.Printf("adjutant-native: shutting down")
				code = 0
			}
		}()
		base = cfg
		watchHivePause(ctx, cfg, logf)
		prov, code = bootstrapFromHive(ctx, cfg)
		setWebhookAgentID(prov.Agent.ID)
		if code == 0 && handOff(provisionedRuntime(prov)) {
			return runtimeswitch.ExitCode
		}
		if code == 0 {
			reportState() // idle, also while a profile cannot be used
			metadata = &watch.MetadataPublisher{SharkfinBin: cfg.SharkfinBin, Logf: logf}
			cfg, prov, code = applyProfileOrWait(ctx, cfg, prov, ctl, func() {
				openDrain()
				// Remove what an earlier run left there: no model is in use.
				metadata.Publish(ctx, runnerMetadata())
			}, logf)
		}
	}
	if code != 0 {
		return code
	}
	if !oneShot {
		ctl.WaitRunning(ctx)
	}
	if ctx.Err() != nil {
		log.Printf("adjutant-native: shutting down")
		return 0
	}

	model := cfg.OpenAIModel
	agentName := cfg.AgentName
	if prov.Agent.Name != "" {
		agentName = prov.Agent.Name
	}
	setWebhookAgent(agentName)
	hookAgent := resolvePromptDoneAgent(cfg, prov)
	if model == "" {
		model = prov.Agent.Model
	}
	if model == "" {
		err := errors.New("no model configured via ADJUTANT_NATIVE_MODEL (or ADJUTANT_OPENAI_MODEL) or Hive")
		log.Printf("adjutant-native: %v", err)
		return configCode(err)
	}

	// Initial provisioning preceded profile resolution, including dispatch.
	if cfg.HiveURL != "" {
		q := memoryQuery(cfg, model)
		var sent hive.ProvisioningQuery
		if needsModelRefetch(prov, model) || (q.ContextWindow > 0 && q.ContextWindow != prov.ContextWindow) {
			sent = q
			if again, err := fetchProvisioning(ctx, cfg, 2, q); err != nil {
				log.Printf("adjutant-native: provisioning refetch for model %q failed; keeping initial memory: %v", model, err)
			} else {
				again.Profile = prov.Profile // the dispatch profile, if any, stays
				prov = again
				setWebhookAgentID(prov.Agent.ID)
				hookAgent = resolvePromptDoneAgent(cfg, prov)
			}
		}
		logMemory("startup", cfg, sent, prov)
	}

	if err := workspace.Sync(ctx, cfg.Workspace, cfg.GitRepo, cfg.GitBranch, toolHelperDir(cfg.StateDir), cfg.GitSSHKeyFile, cfg.GitTokenFile); err != nil {
		log.Printf("adjutant-native: workspace sync failed: %v", err)
		return 1
	}
	if !oneShot && !ctl.WaitRunning(ctx) {
		log.Printf("adjutant-native: shutting down")
		return 0
	}

	bashEnv, err := workspace.GitEnv(toolHelperDir(cfg.StateDir), cfg.GitSSHKeyFile, cfg.GitTokenFile)
	if err != nil {
		log.Printf("adjutant-native: git env setup failed: %v", err)
		return 1
	}
	// Export the canonical provider (Sharkfin agent metadata `provider`, see
	// wi_85318dd0) to the bash tool; the prompt_done hook receives it too.
	bashEnv = append(bashEnv, "ADJUTANT_PROVIDER="+cfg.Provider)
	// The agent's Hive tool bindings, for websearch; a reload refreshes them.
	var bindings toolBindings
	bindings.Set(prov.ToolBindings)
	bashEnv = append(bashEnv, bindings.Environ(cfg)...)
	// The session's handoff writer proof stays runner-side: no shell, job,
	// worker or one-shot ever gets it. Only the save_handoff tool of an
	// authorized handoff turn uses it (handoffTurn), through the Keeper. It stays the one of this boot also when
	// provisioning is read again, so that Hive refuses notes derived from
	// history built with permissions the agent has lost since, and it is
	// dropped for good on a revocation (Keeper.Revoke turns writes off in the
	// Keeper and its HandoffClient for the rest of the boot).
	var author gitauthor.Author       // of a worker
	var reporter *handinreport.Sender // posts a worker's hand-in report
	if flowWorker {
		author = workerAuthor(ctx, cfg, bashEnv)
		bashEnv = append(bashEnv, author.Env...)
		reporter = newHandInReporter(ctx, cfg, workItem)
		bashEnv = append(bashEnv, reporter.Environ()...)
	}
	remoteTools := newWorkerToolVM(toolVM, cfg, bashEnv, author)
	if remoteTools != nil {
		log.Printf("adjutant-native: worker: tools run in a tool VM (%s)", toolvm.BackendEnv)
		if err := remoteTools.prepare(ctx); err != nil {
			log.Printf("adjutant-native: %v", err)
			return 1
		}
	}
	var senderMetadata *watch.MetadataFile // nil (does nothing) without a state directory
	if cfg.StateDir != "" {
		// The Sharkfin CLI puts this file's metadata on each message: workers
		// share their Sharkfin identity, and Sharkfin does not copy presence
		// into a message's account. publishMetadata rewrites it on reload.
		senderMetadata = &watch.MetadataFile{Path: filepath.Join(toolHelperDir(cfg.StateDir), watch.SenderMetadataFile), Mode: toolFileMode(), Logf: logf}
		senderMetadata.Write(modelMetadata(cfg, model))
		bashEnv = append(bashEnv, watch.SenderMetadataEnv+"="+senderMetadata.Path)
	}

	headlessDefault := *promptFile != "" && !cfg.BootstrapFileSet
	var note *handoff.Keeper // nil (does nothing) without Hive and for one-shot runs
	if cfg.HiveURL != "" && !oneShot {
		store, err := hive.NewHandoffClient(cfg.HiveURL, cfg.HiveToken, cfg.HiveTLS, cfg.HiveRetryInterval, prov.HandoffContextRef)
		if err != nil {
			log.Printf("adjutant-native: handoff notes unavailable: %v", err)
		} else {
			note = handoff.Open(ctx, store, prov.Handoff, cfg.StateDir, prov.HandoffContextRef != "", logf)
		}
	}
	promptName, promptProv := agentName, prov
	memoryBudget := hive.MemoryBudget{
		Org:     cfg.HiveOrgMemoryMaxBytes,
		Team:    cfg.HiveTeamMemoryMaxBytes,
		Project: cfg.HiveProjectMemoryMaxBytes,
		Agent:   cfg.HiveMemoryMaxBytes,
	}
	systemPrompt := func() string {
		if remoteTools != nil {
			// Last, because it changes what the other instructions say.
			if fetchItem {
				return composeWorkerSystemPrompt(cfg.FlowTemplate.NoGit, promptName, promptProv, memoryBudget) + "\n\n" + toolvm.Prompt
			}
			return composeSystemPrompt(cfg.BootstrapFile, headlessDefault, promptName, promptProv, memoryBudget) + "\n\n" + toolvm.Prompt
		}
		if fetchItem {
			return composeWorkerSystemPrompt(cfg.FlowTemplate.NoGit, promptName, promptProv, memoryBudget)
		}
		return note.Extend(composeSystemPrompt(cfg.BootstrapFile, headlessDefault, promptName, promptProv, memoryBudget))
	}

	llmClient, err := newCompleter(cfg)
	if err != nil {
		log.Printf("adjutant-native: llm client init failed: %v", err)
		return configCode(err)
	}

	runner := loop.NewRunner(llmClient, model, systemPrompt(), cfg, bashEnv, nil)
	if remoteTools != nil {
		runner.SetToolBackend(toolvm.Tools{VM: toolVM, Local: loop.LocalBash(cfg, bashEnv), Timeout: cfg.BashTimeout, MaxOutputBytes: cfg.BashMaxOutputBytes})
	}
	usage := newUsageLog(cfg, model, logf)
	turnSession.Store(&sessionInfo{id: usage.SessionID()})
	attribution := usagelog.AttributionFromEnv(webhookRuntime, os.Getenv)
	attribution.AgentID = currentWebhookAgentID()
	usage.SetAttribution(attribution)
	runner.SetResponseFunc(usage.Append)
	// inTurn runs fn as one turn and returns the turn ID that its usage and
	// limit lines share with its turn.finished webhook.
	inTurn := func(fn func()) string {
		turnID := webhook.NewEventID()
		usage.SetTurnID(turnID)
		defer usage.SetTurnID("")
		fn()
		return turnID
	}
	if flowWorker {
		runner.SetWorkerLog(logf)
	}
	if cfg.HiveURL != "" {
		// Before each compaction and handoff summary the runner refreshes the
		// agent's authorization, so that no request built from the history
		// carries a stale system prompt. Anything loaded earlier that Hive no
		// longer provides (a document, memory, the agent's access) makes the
		// runner discard the history instead of summarizing it. A refresh that
		// fails otherwise is an error: the runner then sends nothing built
		// from the history rather than the last known, unverified prompt.
		loaded := newLoadedContext(prov)
		// dropHandoffProof turns the save_handoff tool off once permissions
		// were revoked (also mid handoff turn); note.Revoke has turned
		// handoff writes off for the rest of the boot, so no note derived
		// from the revoked history is written, also after access returns.
		dropHandoffProof := func() {
			runner.SetHandoffSaver(nil)
		}
		runner.SetAuthorizationRefresher(func(refreshCtx context.Context) (loop.Authorization, error) {
			q := memoryQuery(cfg, model)
			refreshed, refErr := fetchProvisioning(refreshCtx, cfg, 2, q)
			if refErr != nil {
				if !authorizationRejected(refErr) {
					log.Printf("adjutant-native: provisioning refresh failed; nothing is sent from the conversation until authorization is verified: %v", refErr)
					return loop.Authorization{}, refErr
				}
				log.Printf("adjutant-native: Hive rejected the agent; discarding the conversation and all Hive context: %v", refErr)
				note.Revoke(refreshCtx)
				dropHandoffProof()
				promptProv = withoutHiveContext(promptProv)
				loaded = newLoadedContext(promptProv)
				return loop.Authorization{SystemPrompt: systemPrompt(), Revoked: true}, nil
			}
			logMemory("refresh", cfg, q, refreshed)
			revoked := loaded.revokedBy(refreshed)
			if revoked {
				log.Printf("adjutant-native: context loaded earlier was revoked; discarding the conversation")
				// The pending handoff note came from the revoked context: no
				// rebuild of the prompt may carry it again.
				note.Revoke(refreshCtx)
				dropHandoffProof()
				loaded = newLoadedContext(refreshed)
			} else {
				loaded.add(refreshed)
			}
			promptName, promptProv = cfg.AgentName, refreshed
			if refreshed.Agent.Name != "" {
				promptName = refreshed.Agent.Name
			}
			setWebhookAgentID(refreshed.Agent.ID)
			usage.SetAgentID(refreshed.Agent.ID)
			hookAgent = resolvePromptDoneAgent(cfg, refreshed)
			return loop.Authorization{SystemPrompt: systemPrompt(), Revoked: revoked}, nil
		})
	}
	// authorizedForHandoff refreshes the agent's authorization before a
	// handoff note is derived from the conversation. It is false when that
	// cannot be verified or context loaded earlier was revoked: no note may
	// then be written from it.
	authorizedForHandoff := func(ctx context.Context) bool {
		revoked, err := runner.RefreshAuthorization(ctx)
		switch {
		case err != nil:
			log.Printf("adjutant-native: skipping the handoff turn: %v", err)
			return false
		case revoked:
			log.Printf("adjutant-native: skipping the handoff turn: context loaded earlier was revoked")
			return false
		}
		return true
	}
	errHandoffSkipped := errors.New("handoff skipped: authorization was revoked or could not be verified")
	skippedHandoff := func(context.Context) (string, error) { return "", errHandoffSkipped }
	if oneShot {
		log.Printf("adjutant-native: running one-shot prompt as %s (provider=%s, harness=%s, model=%s, workspace=%s, bytes=%d)", agentName, cfg.Provider, cfg.Harness, model, cfg.Workspace, len(oneShotPrompt))
		rotation := &signInRotation{withdraw: runner.Withdraw}
		runner.SetAcceptedFunc(func() { rotation.accepted(cfg) })
		turn := func(turnCtx context.Context, prompt string) (string, error) {
			rotation.turnStarting(cfg)
			started := time.Now()
			var reply string
			var err error
			turnID := inTurn(func() {
				err = holdTurn(turnCtx, "worker turn", func(turnCtx context.Context) (err error) {
					state.Begin()
					defer state.End()
					reply, err = runner.HandleBurst(turnCtx, prompt)
					return err
				})
			})
			if err != nil && ctx.Err() == nil && turnCtx.Err() != nil && !errors.Is(err, turnCtx.Err()) {
				err = fmt.Errorf("%w: %v", turnCtx.Err(), err) // reported as a timeout
			}
			runPromptDone(ctx, cfg, agentName, hookAgent, model, turnID, runner.LastTurnUsage(), time.Since(started), err)
			return reply, err
		}
		if flowWorker {
			booting = false
			record := newWorkRecord(cfg)
			trace := flowclient.WorkerTrace(ctx, workItem, record.Secret)
			defer trace.Close()
			runner.SetObserver(&recordObserver{ctx: ctx, record: record, trace: trace, handIn: cfg.FlowTemplate.HandIn})
			background := openWorkerJobs(cfg, bashEnv, record, remoteTools, logf)
			defer background.Close()
			return runFlowWorker(ctx, cfg, workItem, oneShotPrompt, model, author, background, remoteTools, record, trace, reporter, rotation, turn, runner.SetNoticeFunc, runner.SetHoldFunc)
		}
		reply, err := turn(ctx, oneShotPrompt)
		if err != nil {
			log.Printf("adjutant-native: one-shot turn failed: %v", err)
			return 1
		}
		if trimmed := strings.TrimSpace(reply); trimmed != "" {
			_, _ = fmt.Fprintln(stdout, trimmed)
		}
		return 0
	}

	log.Printf("adjutant-native: bootstrapped as %s (provider=%s, harness=%s, model=%s, workspace=%s)", agentName, cfg.Provider, cfg.Harness, model, cfg.Workspace)
	notifier := &watch.Notifier{SharkfinBin: cfg.SharkfinBin, Cooldown: quotaNoticeCooldown}

	sharkfinHandle := watch.ResolveHandle(agentName, cfg.SharkfinHandle, cfg.SharkfinHandleSet)
	claimed := ctx.Err() == nil && watch.ClaimHandle(ctx, cfg.SharkfinBin, sharkfinHandle, log.Printf)

	inbox := watch.OpenBurstInbox(filepath.Join(cfg.StateDir, watch.PendingFile), logf)
	steerInbox := watch.OpenBurstInbox(filepath.Join(cfg.StateDir, watch.PendingSteerFile), logf)
	// requeueSteers moves steers the model never saw to the main inbox. They are
	// saved there before leaving the steer file.
	requeueSteers := func() {
		steerInbox.Rollback()
		if leftover := steerInbox.Next(); leftover != "" {
			inbox.Push(leftover)
			steerInbox.Commit()
		}
	}
	requeueSteers() // left by a previous run
	// The runner's own notices (background jobs and schedules) have their own
	// inbox, so that text in them is never searched for mentions or for a channel
	// to reply to.
	noticeInbox := watch.OpenBurstInbox(filepath.Join(cfg.StateDir, watch.PendingJobsFile), logf)
	kept := retry.Open(retry.Options{
		Path:      filepath.Join(cfg.StateDir, retry.File),
		FirstWait: retryFirstWait,
		MaxWait:   retryMaxWait,
		Logf:      logf,
	})
	keyWatch := retry.NewFileWatch(cfg.OpenAIAPIKeyFile)
	// Given to the active turn, but not yet seen by the model.
	newSteers, newNotices := "", ""
	runner.SetSteerFunc(func() string {
		steer := steerInbox.Next()
		if steer != "" {
			newSteers = strings.TrimSpace(newSteers + "\n" + steer)
		}
		return steer
	})
	runner.SetProgressFunc(live.Progress)
	answered := false // the conversation holds at least one model response
	seen := false     // the same for the active turn
	runner.SetAcceptedFunc(func() {
		answered, seen = true, true
		kept.Seen(newSteers, newNotices)
		newSteers, newNotices = "", ""
		inbox.Commit()
		steerInbox.Commit()
		noticeInbox.Commit()
	})

	// publishMetadata is called before each turn and after a profile reload, but
	// sends or writes only after a change or a failure.
	publishMetadata := func() {
		m := modelMetadata(cfg, model)
		metadata.Publish(ctx, m)
		senderMetadata.Write(m)
	}

	var background *jobs.Manager // set below, before the first turn
	// handoffTurn asks the agent for its note. The fallback is a summary of the
	// conversation.
	handoffTurn := func(ctx context.Context, prompt string) func(context.Context) (string, error) {
		turnCtx, cancel := context.WithTimeout(ctx, cfg.HandoffTimeout)
		defer cancel()
		if !authorizedForHandoff(turnCtx) {
			return skippedHandoff
		}
		publishMetadata()
		started := time.Now()
		state.Begin()
		var err error
		if note.CanSave() {
			// The agent saves its note with the save_handoff tool, which
			// Puts it runner-side: the proof never reaches a tool process,
			// and the Put receipt names the note as this drain's. A
			// revocation during the turn turns it off (dropHandoffProof).
			runner.SetHandoffSaver(note.SaveFromTurn)
			defer runner.SetHandoffSaver(nil)
		}
		turnID := inTurn(func() {
			err = holdGate.TryTurn(turnCtx, "handoff turn", func(ctx context.Context) error {
				_, err := runner.HandleBurstAbortingOnRevocation(ctx, prompt+background.HandoffNotice())
				return err
			})
		})
		live.Progress()
		state.End()
		runPromptDone(ctx, cfg, agentName, hookAgent, model, turnID, runner.LastTurnUsage(), time.Since(started), err)
		if errors.Is(err, loop.ErrAuthorizationRevoked) {
			// A compaction during the turn found a revocation: the turn
			// stopped before another request, and no note may be written
			// from the conversation it had.
			log.Printf("adjutant-native: handoff turn aborted: %v", err)
			return skippedHandoff
		}
		if err != nil {
			log.Printf("adjutant-native: handoff turn failed: %v", err)
		} else {
			ctl.TurnCompleted() // a failed handoff turn does not count, the drain can have cut it off
		}
		return func(ctx context.Context) (string, error) {
			sumCtx, cancel := context.WithTimeout(ctx, min(cfg.HandoffTimeout, handoffSummaryTimeout))
			defer cancel()
			started := time.Now()
			state.Begin()
			var summary string
			var err error
			turnID := inTurn(func() {
				err = holdGate.TryTurn(sumCtx, "handoff summary", func(ctx context.Context) (err error) {
					summary, err = runner.SummarizeForHandoff(ctx, hive.MaxHandoffBytes)
					return err
				})
			})
			live.Progress()
			state.End()
			runPromptDone(ctx, cfg, agentName, hookAgent, model, turnID, runner.LastTurnUsage(), time.Since(started), err)
			return summary, err
		}
	}
	endBoot() // from here on the main loop completes drains
	booting = false
	beforeDrained = func(ctx context.Context) {
		if cfg.HandoffTimeout <= 0 {
			return
		}
		if kept.Blocked() {
			log.Printf("adjutant-native: waiting to retry an interrupted turn; skipping the handoff turn, which would fail too")
			return
		}
		if holdGate.Closed() {
			log.Printf("adjutant-native: admission is closed by a hold or pause; skipping the handoff turn")
			return
		}
		note.Save(ctx, answered, func(ctx context.Context) (string, error) {
			p, err := fetchProvisioning(ctx, cfg, 2, hive.ProvisioningQuery{Model: model})
			return p.ShutdownHandoffPrompt, err
		}, handoffTurn)
	}
	background = jobs.Open(jobs.Options{
		StateDir:    cfg.StateDir,
		Workspace:   cfg.Workspace,
		Env:         bashEnv,
		MaxJobs:     cfg.BgMaxJobs,
		Timeout:     cfg.BgTimeout,
		MaxTimeout:  cfg.BgMaxTimeout,
		LogMaxBytes: int64(cfg.BgLogMaxBytes),
		Notify:      noticeInbox.Push,
		Refuse: func() string {
			if why := holdGate.Refusal(); why != "" {
				return why
			}
			if ctl.Active() {
				return "the runner is about to be restarted, which would stop the job; start it after the restart"
			}
			return ""
		},
		Logf: logf,
	})
	// Stop jobs as soon as a shutdown begins, not only after the active turn.
	context.AfterFunc(ctx, background.Close)
	// With FLOW_URL set, Flow keeps the schedules and sends their firings as
	// wakes over an outbound stream; the local timer does not run.
	var schedules *cron.Manager
	var wakesWG sync.WaitGroup
	if flowclient.Enabled(os.Getenv) {
		cron.WarnLegacy(cfg.StateDir, logf)
		if fc, err := flowclient.NewFromEnv(os.Getenv); err != nil {
			log.Printf("adjutant-native: flow wakes unavailable: %v", err)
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
	jobManager.Store(background)
	// There is no agent process: the runner is ready once it can take a turn.
	// A model the provider refuses only shows in the first one.
	ctl.SetBoot(drain.Boot{ProfileRevision: cfg.ProfileRevision, Ready: true})
	openDrain()
	publishMetadata()
	// Hive learns which profile_revision runs here (fail-open, in the background).
	applied := hive.NewAppliedReporter(cfg.HiveURL, cfg.HiveToken, cfg.HiveTLS, logf)
	applied.Report(ctx, appliedProfile(cfg, model))
	reloader := newProfileReloader(ctx, base, &cfg, &model, &bashEnv, &bindings, runner, usage, ctl, publishMetadata, applied, logf)
	if reloader != nil {
		// Before a runtime switch, hand the conversation over as a handoff
		// note, which the other runtime resumes from: written by the agent, or
		// during a provider-limit backoff, when no model call can succeed, as
		// a transcript the runner writes itself.
		reloader.Switch = func(runtime string) bool {
			if runtimeswitch.Target(os.Getenv, config.RuntimeName, runtime) == "" {
				return false
			}
			turn := handoffTurn
			if kept.Blocked() || cfg.HandoffTimeout <= 0 {
				turn = func(ctx context.Context, _ string) func(context.Context) (string, error) {
					if !authorizedForHandoff(ctx) {
						return skippedHandoff
					}
					return func(context.Context) (string, error) {
						return runner.TranscriptForHandoff(hive.MaxHandoffBytes), nil
					}
				}
			}
			if !holdGate.Closed() {
				note.Save(ctx, answered, func(ctx context.Context) (string, error) {
					p, err := fetchProvisioning(ctx, cfg, 2, hive.ProvisioningQuery{Model: model})
					return p.ShutdownHandoffPrompt, err
				}, turn)
			}
			return handOff(runtime)
		}
	}

	var turnMu sync.Mutex
	var turnActive bool

	heldHandle := ""
	if claimed {
		heldHandle = sharkfinHandle
	}
	recent := watch.StartRecent(ctx, watch.RecentOptions{ // nil (empty) after the first turn
		SharkfinBin: cfg.SharkfinBin,
		StateDir:    cfg.StateDir,
		Names:       []string{agentName, prov.Agent.ID},
		Handle:      heldHandle,
		MaxMessages: cfg.RecentMessagesMax,
		MaxBytes:    cfg.RecentMessagesMaxBytes,
		Logf:        logf,
	})

	var watchWG sync.WaitGroup
	watchWG.Add(1)
	go func() {
		defer watchWG.Done()
		watch.StartWatchLoop(ctx, cfg.SharkfinBin, cfg.WatchBurst, cfg.StateDir, nil, func(b string) {
			turnMu.Lock()
			defer turnMu.Unlock()
			// During a drain the last turn is not redirected; messages wait in the inbox.
			if turnActive && !ctl.Active() && watch.IsUrgentHumanMention(b, agentName, sharkfinHandle) {
				log.Printf("adjutant-native: urgent user mention received mid-turn; queueing soft steer for next step")
				steerInbox.Push(b)
				return
			}
			inbox.Push(b)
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
		wg.Go(state.Close)
		// The role handle is kept across routine restarts: Sharkfin's listen
		// grace covers the gap, and the next boot's claim is a no-op.
		watchWG.Wait()
		wakesWG.Wait()
		background.Close()
		schedules.Close()
		// Saves retry here only if one failed earlier (logged).
		_ = inbox.Flush()
		_ = steerInbox.Flush()
		_ = noticeInbox.Flush()
		_ = kept.Flush()
		wg.Wait()
	}()

	notice := ""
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
			log.Printf("adjutant-native: shutting down")
			return 0
		}
		// A Flow hold or a Hive pause latched admission: the inbox, cron notices, retries and
		// profile reloads all wait; health stays up.
		if holdGate.Closed() {
			releaseIdleDevices()
		}
		if holdIdle(ctx, &live) {
			continue
		}
		if ctl.Active() {
			holdCtx, endHold := ctx, func() {}
			if sleeping {
				holdCtx, endHold = idle.Hold(ctx, ctl, logf, inbox.Notify(), noticeInbox.Notify(), steerInbox.Notify())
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
					return inbox.Pending() + noticeInbox.Pending() + steerInbox.Pending()
				}) {
					asleep.Store(true) // agent.state_changed: stopped, reason sleep
					return idle.ExitCode
				}
			}
			live.Progress()
			if note.DrainEnded(ctx) {
				notice = handoff.CancelledNotice
			}
			continue
		}
		// The first turn after a restart resumes from the handoff note on its
		// own; saved messages follow in the next turn.
		resumeOnly := note.Due()
		if wait := kept.Wait(); !resumeOnly && wait > 0 {
			// Newer messages and notices stay in their inboxes until the retry.
			// A sign-in file that changed, or a new message, ends the wait.
			if keyWatch.Changed() && kept.Reason() == drain.ReasonSignIn && kept.RetryNow("the sign-in file changed") {
				continue
			}
			releaseIdleDevices()
			live.Idle()
			select {
			case <-ctx.Done():
			case <-drainChanged:
			case <-inbox.Notify():
				kept.RetryNow("new message")
			case <-time.After(min(wait, credentialPoll)):
			}
			continue
		}
		keyWatch.Changed() // a change while nothing is held is not news
		burst := ""
		if !resumeOnly {
			burst = inbox.Next()
		}
		retrying := !resumeOnly && kept.Held()
		// Includes interrupted jobs and missed reminders after a restart, which the
		// resume turn needs.
		notices := noticeInbox.Next()
		if burst == "" && notices == "" && !resumeOnly && !retrying {
			live.Idle()
			idleWait = true
			boot := ctl.Boot()
			_, tasks, _ := ctl.BackgroundTasks()
			releaseDevices(deviceCtl, tasks)
			due, recheck := sleeper.Observe(idle.Activity{
				BackgroundTasks: tasks,
				SignIn:          !boot.Ready || boot.AwaitingSignIn,
				UrgentMention:   steerInbox.Pending() != "",
			}, cfg.SleepAfter, idle.Never(oneShot, flowclient.Enabled(os.Getenv), prov.CanWake()))
			if due {
				sleptAfter, sleeping = sleeper.IdleFor(), true
				log.Printf("adjutant-native: sleep: idle for %s; draining to go to sleep", idle.Minutes(sleptAfter))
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
			case <-inbox.Notify():
			case <-noticeInbox.Notify():
			case <-look:
			}
			continue
		}

		// A profile saved in Hive with apply_immediately: false applies here.
		if reloader.Check(ctx); reloader.Switched() {
			return runtimeswitch.ExitCode
		}

		turnMu.Lock()
		turnActive = true
		turnMu.Unlock()

		turnText := notice + burst
		// rawFresh is the only part of turnText supplied as fresh input. A
		// resume or retry turn has none that can be told apart from its
		// scaffolding: a revocation during it ends the turn (not retried).
		rawFresh := ""
		if !resumeOnly && !retrying {
			rawFresh = burst
		}
		if retrying {
			turnText = notice + kept.Prompt(burst)
		}
		if notices != "" {
			turnText = strings.TrimLeft(turnText+"\n\n"+notices, "\n")
		}
		if list := recent.Text(kept.Messages() + "\n" + inbox.Pending() + "\n" + steerInbox.Pending()); list != "" {
			turnText = strings.TrimSpace(list + "\n\n" + turnText)
		}
		resuming := note.Pending()
		if resuming {
			turnText = strings.TrimSpace(handoff.ResumePrompt + "\n\n" + turnText)
			note.Begin()
		}
		if !resumeOnly {
			kept.Begin(burst)
			if kept.Saved() {
				inbox.Commit() // burst is saved with the retry now
			}
		}
		seen, newSteers, newNotices = false, "", notices

		publishMetadata()
		started := time.Now()
		state.Begin()
		var err error
		turnID := inTurn(func() { // the last turn after a used-up budget is part of it
			err = holdTurn(ctx, "turn", func(ctx context.Context) error {
				return turnBudget(cfg, runner.SetNoticeFunc).Run(ctx, turnText, func(ctx context.Context, text string) error {
					// After a revocation only rawFresh survives, never the
					// recent context, notices or resume instructions around it.
					raw := text
					if text == turnText {
						raw = rawFresh
					}
					_, err := runner.HandleBurstWithRawInput(ctx, text, raw)
					return err
				})
			})
		})
		live.Progress()
		state.End()
		runPromptDone(ctx, cfg, agentName, hookAgent, model, turnID, runner.LastTurnUsage(), time.Since(started), err)

		turnMu.Lock()
		turnActive = false
		turnMu.Unlock()
		reason := failureReason(err)
		// A turn that a Flow hold or an emergency stop cancelled is never resumed
		// or retried, also if the agent runs again by now: the next start is
		// fresh. An after-turn pause cancels nothing: a turn that fails in it is
		// retried like any other.
		heldTurn := err != nil && (errors.Is(err, hold.ErrInterrupted) || errors.Is(err, hold.ErrReleased) || holdGate.Interrupting())
		keep := !heldTurn && err != nil && ctx.Err() == nil && retry.Retryable(reason)
		if keep {
			// What the model has not seen leaves the conversation and is sent
			// again; the rest stays there and is not repeated.
			runner.Withdraw()
			kept.Fail(reason, llm.RetryAfter(err))
			inbox.Commit()
			noticeInbox.Rollback()
		} else if ctx.Err() == nil {
			// Normally already committed by the first completion; a turn that
			// failed before it is reported below, not retried. On shutdown an
			// unseen burst stays saved for the next boot instead.
			inbox.Commit()
			noticeInbox.Commit()
			kept.Done(err == nil)
		}
		if seen || !keep { // added once: any other failed turn stays in the conversation
			notice, recent = "", nil
		}
		requeueSteers()
		if resuming && keep {
			note.Postpone()
		} else if resuming && ctx.Err() == nil {
			note.End(ctx, err == nil)
			if err != nil && !note.Pending() {
				runner.SetSystemPrompt(systemPrompt()) // given up: withdraw the note
			}
		}

		if err == nil {
			ctl.TurnCompleted()
		} else {
			if ctx.Err() != nil {
				log.Printf("adjutant-native: shutting down during turn")
				return 0
			}
			if heldTurn {
				log.Printf("adjutant-native: turn cancelled by a hold or an emergency stop; it is not resumed: %v", err)
				continue
			}
			ctl.PromptFailed(reason, healthDetail(cfg, err))
			log.Printf("adjutant-native: turn error: %v", err)
			if errors.Is(err, llm.ErrRateLimited) && !kept.Notified() {
				if keep {
					burst = kept.Messages()
				}
				if surfaceQuotaError(ctx, notifier, burst, cfg.Provider, model, err, keep) {
					kept.SetNotified()
				}
			}
		}
	}
}

// resolveConfig loads env config, overlays the Hive profile (when HIVE_URL is
// set and Hive returns one) and finalizes it. A non-zero code is the process
// exit status (2 = configuration error, do not restart-loop); exitCode gives
// the one of a configuration error. A worker's dispatch profile
// (ADJUTANT_DISPATCH_PROFILE_JSON) replaces the Hive profile; if it cannot be
// used, the code is 2, or worker.ExitSignIn for a missing secret. The code is
// runtimeswitch.ExitCode after a hand-over to the other runtime.
func resolveConfig(ctx context.Context, exitCode func(error) int, worker bool) (config.Config, hive.ProvisioningResponse, int) {
	return resolveConfigOpts(ctx, exitCode, worker, false)
}

// resolveConfigOpts is resolveConfig; with allowNonAgent, a Hive identity that
// is not a registered agent (HTTP 403/404 on /v1/agents/me*) falls back to the
// env config instead of failing.
func resolveConfigOpts(ctx context.Context, exitCode func(error) int, worker, allowNonAgent bool) (config.Config, hive.ProvisioningResponse, int) {
	var prov hive.ProvisioningResponse
	// The dispatch profile decides the runtime of a worker, not the Hive
	// profile. The env config may be for the other runtime only, so this comes
	// before it is read.
	if worker && handOff(config.DispatchRuntime(os.Getenv(config.DispatchProfileEnv))) {
		return config.Config{}, prov, runtimeswitch.ExitCode
	}
	base, code := loadConfig(exitCode)
	if code != 0 {
		return base, prov, code
	}
	if worker && base.FlowTemplateErr != nil {
		log.Printf("adjutant-native: worker: config error: %v", base.FlowTemplateErr)
		return base, prov, 2
	}
	dispatch, err := dispatchProfile(base, worker, os.Getenv)
	if err != nil {
		log.Printf("adjutant-native: worker: the dispatch profile cannot be used: %s", profileboot.Sanitize(err))
		return base, prov, 2
	}
	base.Dispatched = dispatch != nil
	if prov, code = bootstrapFromHiveOpts(ctx, base, allowNonAgent); code != 0 {
		return base, prov, code
	}
	if dispatch != nil {
		prov.Profile = dispatch
		log.Printf("adjutant-native: worker: using the dispatch profile (account=%s, provider=%s, model=%s) instead of the Hive profile", dispatch.Account, dispatch.Provider, dispatch.Model)
	}
	if dispatch == nil && handOff(provisionedRuntime(prov)) {
		return base, prov, runtimeswitch.ExitCode
	}
	cfg, err := applyConfig(base, prov.Profile)
	if err != nil {
		if dispatch != nil {
			// Never the Hive profile or the env config instead: another account.
			code := dispatchExitCode(err)
			log.Printf("adjutant-native: worker: the dispatch profile cannot be used (exiting with code %d): %s", code, profileboot.Sanitize(err))
			return cfg, prov, code
		}
		log.Printf("adjutant-native: %v", err)
		return cfg, prov, exitCode(err)
	}
	return cfg, prov, 0
}

// loadConfig loads the unresolved env config. A failure is logged and returns a
// non-zero exit code.
func loadConfig(exitCode func(error) int) (config.Config, int) {
	cfg, err := config.LoadUnresolved()
	if err != nil {
		log.Printf("adjutant-native: config error: %v", err)
		return cfg, exitCode(err)
	}
	return cfg, 0
}

// bootstrapFromHive gets the provisioning, which is empty without Hive. A
// failure is logged and returns a non-zero exit code.
func bootstrapFromHive(ctx context.Context, cfg config.Config) (hive.ProvisioningResponse, int) {
	return bootstrapFromHiveOpts(ctx, cfg, false)
}

func bootstrapFromHiveOpts(ctx context.Context, cfg config.Config, allowNonAgent bool) (hive.ProvisioningResponse, int) {
	if cfg.HiveURL == "" {
		return hive.ProvisioningResponse{}, 0
	}
	prov, err := fetchProvisioning(ctx, cfg, cfg.HiveRetryAttempts, hive.ProvisioningQuery{})
	if err != nil {
		if allowNonAgent && hive.IsNotAgentError(err) && !errors.Is(err, hive.ErrRuntimeMismatch) {
			log.Printf("adjutant-native: this Hive identity is not a registered agent (%v); using the env config without a Hive profile", err)
			return hive.ProvisioningResponse{}, 0
		}
		if errors.Is(err, hive.ErrRuntimeMismatch) && !cfg.Dispatched && handOff(provisionedRuntime(prov)) {
			return prov, runtimeswitch.ExitCode
		}
		log.Printf("adjutant-native: hive bootstrap failed: %v", err)
		if errors.Is(err, hive.ErrRuntimeMismatch) {
			return prov, 2
		}
		return prov, 1
	}
	return prov, 0
}

func configExitCode(err error) int {
	if errors.Is(err, config.ErrInvalidProvider) || errors.Is(err, config.ErrProfile) {
		return 2
	}
	return 1
}

// applyConfig overlays profile (may be nil) on base and finalizes the result.
func applyConfig(base config.Config, profile *config.Profile) (config.Config, error) {
	cfg := base
	if profile != nil {
		if err := cfg.ApplyProfile(profile); err != nil {
			return cfg, fmt.Errorf("hive profile error: %w", err)
		}
	}
	before := cfg.OpenAIBaseURL
	if err := cfg.Finalize(); err != nil {
		return cfg, fmt.Errorf("config error: %w", err)
	}
	if profile != nil {
		log.Printf("adjutant-native: applied hive profile (account=%s, provider=%s, harness=%s, model=%s, profile_revision=%d, keyed=%t)",
			profile.Account, cfg.Provider, cfg.Harness, cfg.OpenAIModel, cfg.ProfileRevision, cfg.OpenAIAPIKey != "")
	}
	if cfg.LocalMode != "" && before != "" && before != cfg.OpenAIBaseURL {
		log.Printf("adjutant-native: local mode: rewrote loopback base URL to %s", config.HostGateway(cfg.LocalMode))
	}
	return cfg, nil
}

// newCompleter builds the inference client for cfg.Harness: the Chat
// Completions client (openai-loop), the Responses API client (responses-loop)
// or the Anthropic Messages API client (anthropic-loop).
func newCompleter(cfg config.Config) (loop.Completer, error) {
	if cfg.Harness == config.HarnessAnthropicLoop {
		return anthropic.NewClient(anthropic.Options{
			BaseURL:          cfg.OpenAIBaseURL,
			APIKey:           cfg.OpenAIAPIKey,
			AuthScheme:       cfg.AnthropicAuthScheme,
			KeyFile:          cfg.OpenAIAPIKeyFile,
			TLS:              cfg.OpenAITLS,
			MaxTokens:        cfg.AnthropicMaxTokens,
			Thinking:         cfg.AnthropicThinking,
			Effort:           cfg.AnthropicEffort,
			PromptCache:      cfg.AnthropicPromptCache,
			ServerCompaction: cfg.AnthropicServerCompaction,
			MaxRetries:       cfg.LLMMaxRetries,
			Temperature:      cfg.Temperature,
			TopP:             cfg.TopP,
			ExtraBody:        cfg.ExtraBody,
		})
	}
	retry := llm.DefaultRetryPolicy()
	retry.MaxRetries = cfg.LLMMaxRetries
	if cfg.LLMRetryMaxDelay > 0 {
		retry.MaxDelay = cfg.LLMRetryMaxDelay
	}
	if cfg.Harness == config.HarnessResponsesLoop {
		return newResponsesClient(llm.ResponsesOptions{
			BaseURL:     cfg.OpenAIBaseURL,
			APIKey:      cfg.OpenAIAPIKey,
			KeyFile:     cfg.OpenAIAPIKeyFile,
			TLS:         cfg.OpenAITLS,
			Retry:       retry,
			PlanUsage:   cfg.PlanUsage,
			Temperature: cfg.Temperature,
			TopP:        cfg.TopP,
			ExtraBody:   cfg.ExtraBody,
		})
	}
	c, err := llm.NewClient(cfg.OpenAIBaseURL, cfg.OpenAIAPIKey, cfg.OpenAITLS)
	if err != nil {
		return nil, err
	}
	c.SetKeyFile(cfg.OpenAIAPIKeyFile)
	c.SetProvider(cfg.Provider)
	c.SetEchoReasoningContent(cfg.EchoReasoningContent)
	c.SetExtraBody(cfg.ExtraBody)
	c.SetSampling(cfg.Temperature, cfg.TopP)
	c.SetRetryPolicy(retry)
	return c, nil
}

// handoffSummaryTimeout bounds the fallback summary after a handoff turn that
// saved no note.
const handoffSummaryTimeout = time.Minute

// quotaNoticeCooldown bounds quota notices to one per channel per window.
const quotaNoticeCooldown = 15 * time.Minute

// surfaceQuotaError tells the requesting channel that the provider quota / rate
// limit is exhausted, and whether the messages are kept for a retry. The runner
// keeps running (no crash-loop). It reports whether the notice was posted.
func surfaceQuotaError(ctx context.Context, n *watch.Notifier, burst, provider, model string, turnErr error, kept bool) bool {
	channel := watch.ChannelFromBurst(burst)
	if channel == "" {
		log.Printf("adjutant-native: quota exhausted; no channel found in burst to notify")
		return false
	}
	outcome := "I could not process the last message after bounded retries. Please resend later or switch provider."
	if kept {
		outcome = "I keep the messages I have not finished and try again by myself until it works; there is no need to resend them."
	}
	text := fmt.Sprintf("⚠️ LLM provider quota / rate limit exhausted (provider=%s, model=%s). %s Detail: %s",
		provider, model, outcome, truncate(turnErr.Error(), 300))
	sent, err := n.Notify(ctx, channel, text)
	switch {
	case err != nil:
		log.Printf("adjutant-native: quota notice to #%s failed: %v", channel, err)
	case sent:
		log.Printf("adjutant-native: posted quota notice to #%s", channel)
	}
	return sent && err == nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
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

// runnerMetadata describes this runner without a usable configuration.
func runnerMetadata() watch.Metadata {
	return watch.Metadata{Runtime: config.RuntimeName, AdjutantVersion: adjutantVersion(), HoldTarget: holdTarget}
}

// modelMetadata describes this runner on the resolved cfg and model. The
// harness is part of the runner, so it has no version of its own.
func modelMetadata(cfg config.Config, model string) watch.Metadata {
	m := runnerMetadata()
	m.Harness, m.Provider, m.Model = cfg.Harness, cfg.Provider, model
	// The Hive account name of the applied (or dispatch) profile, never a
	// credential; "" clears it. The revision only of a Hive profile.
	m.Account, m.ProfileRevision = metadataIdentity(cfg, os.Getenv)
	// The target is not a provider report, even when it includes a version.
	m.RequestedModel = model
	return m
}

// metadataIdentity returns the account in use and the profile revision of cfg.
// The account of the applied profile comes first (for a worker, the dispatch
// profile replaces the Hive one), then its Allot account, then ALLOT_ACCOUNT.
// The revision comes only from a Hive profile: dispatch profiles have none.
func metadataIdentity(cfg config.Config, getenv func(string) string) (account string, revision int64) {
	account = strings.TrimSpace(cfg.Account)
	if account == "" {
		account = strings.TrimSpace(cfg.AllotAccount)
	}
	if account == "" {
		account = strings.TrimSpace(getenv("ALLOT_ACCOUNT"))
	}
	if !cfg.Dispatched && cfg.ProfileRevision > 0 {
		revision = cfg.ProfileRevision
	}
	return account, revision
}

// turnStatus maps a HandleBurst outcome to ADJUTANT_TURN_STATUS.
func turnStatus(ctx context.Context, err error) string {
	switch {
	case err == nil:
		return hook.StatusOK
	case errors.Is(err, context.DeadlineExceeded):
		return hook.StatusTimeout
	case ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, hold.ErrInterrupted):
		return hook.StatusCancelled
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

// runPromptDone invokes the bounded, fail-open prompt_done hook (no-op when
// ADJUTANT_PROMPT_DONE_HOOK resolves to "").
//
// It also emits the turn.finished webhook (fail-open, never blocks).
// agentName is the name reported in the webhook; agent is the hook's slug,
// display name and ID (see resolvePromptDoneAgent). turnID is the webhook's
// turn_id.
func runPromptDone(ctx context.Context, cfg config.Config, agentName string, agent promptDoneAgent, model, turnID string, usage llm.Usage, dur time.Duration, turnErr error) hook.Result {
	emitTurnFinished(cfg, agentName, model, turnID, usage, dur, turnStatus(ctx, turnErr), turnErr)
	return hook.RunPromptDone(ctx, hook.Config{
		Hook:      cfg.PromptDoneHook,
		Args:      cfg.PromptDoneArgs,
		Timeout:   cfg.PromptDoneTimeout,
		Workspace: cfg.Workspace,
	}, hook.Meta{
		AgentName:        agent.Slug,
		AgentDisplayName: agent.DisplayName,
		AgentID:          agent.ID,
		Runtime:          "openai",
		Account:          cfg.Account,
		Provider:         cfg.Provider,
		Model:            model,
		AllotAccount:     cfg.AllotAccount,
		AllotProvider:    cfg.AllotProvider,
		StateDir:         agentStateDir(cfg),
		Workspace:        cfg.Workspace,
		Status:           turnStatus(ctx, turnErr),
		Duration:         dur,
		Usage: &hook.Usage{
			Model:            model,
			PromptTokens:     usage.PromptTokens,
			CompletionTokens: usage.CompletionTokens,
			TotalTokens:      usage.TotalTokens,
		},
	}, func(format string, args ...any) {
		log.Printf("adjutant-native: "+format, args...)
	})
}

func readPromptInput(path string, stdin io.Reader) (string, error) {
	var data []byte
	var err error
	if path == "-" {
		data, err = io.ReadAll(io.LimitReader(stdin, maxPromptFileBytes+1))
	} else {
		f, openErr := os.Open(path)
		if openErr != nil {
			return "", openErr
		}
		defer f.Close()
		data, err = io.ReadAll(io.LimitReader(f, maxPromptFileBytes+1))
	}
	if err != nil {
		return "", err
	}
	if len(data) > maxPromptFileBytes {
		return "", fmt.Errorf("prompt exceeds %d byte limit", maxPromptFileBytes)
	}
	prompt := strings.TrimSpace(string(data))
	if prompt == "" {
		return "", errors.New("prompt is empty")
	}
	return prompt, nil
}

func composeSystemPrompt(path string, headlessDefault bool, agentName string, prov hive.ProvisioningResponse, budget hive.MemoryBudget) string {
	base := loadBootstrapPrompt(path, headlessDefault, agentName)
	if prov.MemoryDisabled {
		base = hive.StripMemoryGuidance(base)
	}
	formatted := hive.FormatProvisioning(prov, budget)
	if formatted == "" {
		return base
	}
	return base + "\n\n---\n\n" + formatted
}

// composeWorkerSystemPrompt is what adjutant-acp tells a Flow worker before the
// work item.
func composeWorkerSystemPrompt(noGit bool, agentName string, prov hive.ProvisioningResponse, budget hive.MemoryBudget) string {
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

func loadBootstrapPrompt(path string, headlessDefault bool, agentName string) string {
	if headlessDefault {
		return fmt.Sprintf("Agent identity: %s\n\n%s", agentName, defaultHeadlessBootstrapPrompt)
	}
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
	return spawn.Tool(ctx, "", nil, name, args...)
}
