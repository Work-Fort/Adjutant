// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Work-Fort/Adjutant/openai/internal/config"
	"github.com/Work-Fort/Adjutant/openai/internal/hive"
	"github.com/Work-Fort/Adjutant/openai/internal/llm"
	"github.com/Work-Fort/Adjutant/openai/internal/loop"
	"github.com/Work-Fort/Adjutant/openai/internal/watch"
	"github.com/Work-Fort/Adjutant/openai/internal/workspace"
)

const maxPromptFileBytes = 4 << 20

const defaultBootstrapPrompt = `You are a WorkFort agent running inside a container environment.
Use your bash tool and installed CLI utilities (such as sharkfin, git, mise, jq, and curl) to inspect context and carry out tasks.
Always reply to Sharkfin messages before starting work, and never print or commit secret keys or credentials.`

const defaultHeadlessBootstrapPrompt = `You are a WorkFort agent running in one-shot headless mode inside a container environment.
Use your bash tool and installed CLI utilities directly in your workspace to carry out and verify the requested task, then return a concise final answer.
Never print or commit secret keys or credentials.`

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout))
}

func run(args []string, stdin io.Reader, stdout io.Writer) int {
	log.SetFlags(log.LstdFlags | log.LUTC)

	fs := flag.NewFlagSet("adjutant-openai", flag.ContinueOnError)
	promptFile := fs.String("prompt-file", "", "Run one prompt turn from file path ('-' for stdin) and exit")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		log.Printf("adjutant-openai: unexpected positional arguments: %v", fs.Args())
		return 2
	}

	var oneShotPrompt string
	if *promptFile != "" {
		var err error
		oneShotPrompt, err = readPromptInput(*promptFile, stdin)
		if err != nil {
			log.Printf("adjutant-openai: read prompt-file failed: %v", err)
			return 1
		}
	}

	cfg, err := config.Load()
	if err != nil {
		log.Printf("adjutant-openai: config error: %v", err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	model := cfg.OpenAIModel
	agentName := cfg.AgentName
	var prov hive.ProvisioningResponse
	if cfg.HiveURL != "" {
		prov, err = hive.FetchProvisioning(ctx, cfg.HiveURL, cfg.HiveToken, cfg.HiveTLS, cfg.HiveRetryAttempts, cfg.HiveRetryInterval, cfg.ExpectedRuntime)
		if err != nil {
			log.Printf("adjutant-openai: hive bootstrap failed: %v", err)
			if errors.Is(err, hive.ErrRuntimeMismatch) {
				return 2
			}
			return 1
		}
		if prov.Agent.Name != "" {
			agentName = prov.Agent.Name
		}
		if model == "" {
			model = prov.Agent.Model
		}
	}
	if model == "" {
		log.Printf("adjutant-openai: no model configured via ADJUTANT_OPENAI_MODEL or Hive")
		return 1
	}

	if err := workspace.Sync(ctx, cfg.Workspace, cfg.GitRepo, cfg.GitBranch, cfg.StateDir, cfg.GitSSHKeyFile, cfg.GitTokenFile); err != nil {
		log.Printf("adjutant-openai: workspace sync failed: %v", err)
		return 1
	}

	bashEnv, err := workspace.GitEnv(cfg.StateDir, cfg.GitSSHKeyFile, cfg.GitTokenFile)
	if err != nil {
		log.Printf("adjutant-openai: git env setup failed: %v", err)
		return 1
	}

	headlessDefault := *promptFile != "" && !cfg.BootstrapFileSet
	systemPrompt := composeSystemPrompt(cfg.BootstrapFile, headlessDefault, agentName, prov, cfg.HiveMemoryMaxBytes)

	llmClient, err := llm.NewClient(cfg.OpenAIBaseURL, cfg.OpenAIAPIKey, cfg.OpenAITLS)
	if err != nil {
		log.Printf("adjutant-openai: llm client init failed: %v", err)
		return 1
	}

	runner := loop.NewRunner(llmClient, model, systemPrompt, cfg, bashEnv, nil)
	if cfg.HiveURL != "" {
		runner.SetSystemPromptRefresher(func(refreshCtx context.Context) (string, error) {
			refreshed, refErr := hive.FetchProvisioning(refreshCtx, cfg.HiveURL, cfg.HiveToken, cfg.HiveTLS, 2, cfg.HiveRetryInterval, cfg.ExpectedRuntime)
			if refErr != nil {
				return "", refErr
			}
			refName := cfg.AgentName
			if refreshed.Agent.Name != "" {
				refName = refreshed.Agent.Name
			}
			return composeSystemPrompt(cfg.BootstrapFile, headlessDefault, refName, refreshed, cfg.HiveMemoryMaxBytes), nil
		})
	}

	if *promptFile != "" {
		log.Printf("adjutant-openai: running one-shot prompt as %s (model=%s, workspace=%s, bytes=%d)", agentName, model, cfg.Workspace, len(oneShotPrompt))
		reply, err := runner.HandleBurst(ctx, oneShotPrompt)
		if err != nil {
			log.Printf("adjutant-openai: one-shot turn failed: %v", err)
			return 1
		}
		if trimmed := strings.TrimSpace(reply); trimmed != "" {
			_, _ = fmt.Fprintln(stdout, trimmed)
		}
		return 0
	}

	log.Printf("adjutant-openai: bootstrapped as %s (model=%s, workspace=%s)", agentName, model, cfg.Workspace)

	sharkfinHandle := watch.ResolveHandle(agentName, cfg.SharkfinHandle, cfg.SharkfinHandleSet)
	if ctx.Err() == nil && watch.ClaimHandle(ctx, cfg.SharkfinBin, sharkfinHandle, log.Printf) {
		defer watch.ReleaseHandle(cfg.SharkfinBin, sharkfinHandle, log.Printf)
	}

	inbox := watch.NewBurstInbox()
	var turnMu sync.Mutex
	var turnActive bool
	var turnStarted time.Time
	var turnCancel context.CancelFunc
	var preempted atomic.Bool

	var watchWG sync.WaitGroup
	watchWG.Add(1)
	go func() {
		defer watchWG.Done()
		watch.StartWatchLoop(ctx, cfg.SharkfinBin, cfg.WatchBurst, cfg.StateDir, inbox, func(b string) {
			if !watch.IsUrgentHumanMention(b, agentName, sharkfinHandle) {
				return
			}
			turnMu.Lock()
			ok := turnActive && (cfg.PreemptGrace <= 0 || time.Since(turnStarted) >= cfg.PreemptGrace)
			cancel := turnCancel
			if ok {
				preempted.Store(true)
			}
			turnMu.Unlock()
			if ok && cancel != nil {
				log.Printf("adjutant-openai: urgent user mention received mid-turn; interrupting active turn")
				cancel()
			}
		}, log.Printf)
	}()
	defer func() {
		stop()
		watchWG.Wait()
	}()

	interruptedNotice := ""
	for {
		burst := inbox.Drain()
		if burst == "" {
			if ctx.Err() != nil {
				log.Printf("adjutant-openai: shutting down")
				return 0
			}
			select {
			case <-ctx.Done():
				log.Printf("adjutant-openai: shutting down")
				return 0
			case <-inbox.Notify():
				continue
			}
		}

		turnBurst := burst
		if interruptedNotice != "" {
			turnBurst = interruptedNotice + turnBurst
			interruptedNotice = ""
		}

		turnCtx, cancelTurn := context.WithCancel(ctx)
		preempted.Store(false)
		turnMu.Lock()
		turnActive = true
		turnStarted = time.Now()
		turnCancel = cancelTurn
		turnMu.Unlock()

		_, err := runner.HandleBurst(turnCtx, turnBurst)

		turnMu.Lock()
		turnActive = false
		turnCancel = nil
		turnMu.Unlock()
		cancelTurn()

		if err != nil {
			if ctx.Err() != nil {
				log.Printf("adjutant-openai: shutting down during turn")
				return 0
			}
			if preempted.Swap(false) {
				log.Printf("adjutant-openai: turn interrupted cleanly; delivering queued urgent message")
				interruptedNotice = "[Your previous turn was interrupted by an urgent user message; address it promptly and report current status.]\n\n"
				continue
			}
			log.Printf("adjutant-openai: turn error: %v", err)
		}
	}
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

func composeSystemPrompt(path string, headlessDefault bool, agentName string, prov hive.ProvisioningResponse, maxMemoryBytes int) string {
	base := loadBootstrapPrompt(path, headlessDefault, agentName)
	formatted := hive.FormatProvisioning(prov, maxMemoryBytes)
	if formatted == "" {
		return base
	}
	return base + "\n\n---\n\n" + formatted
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
