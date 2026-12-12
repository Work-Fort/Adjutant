// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/Work-Fort/Adjutant/openai/internal/config"
	"github.com/Work-Fort/Adjutant/openai/internal/hive"
	"github.com/Work-Fort/Adjutant/openai/internal/llm"
	"github.com/Work-Fort/Adjutant/openai/internal/loop"
	"github.com/Work-Fort/Adjutant/openai/internal/watch"
	"github.com/Work-Fort/Adjutant/openai/internal/workspace"
)

const defaultBootstrapPrompt = `You are a WorkFort agent running inside a container environment.
Use your bash tool and installed CLI utilities (such as sharkfin, git, mise, jq, and curl) to inspect context and carry out tasks.
Always reply to Sharkfin messages before starting work, and never print or commit secret keys or credentials.`

func main() {
	os.Exit(run())
}

func run() int {
	log.SetFlags(log.LstdFlags | log.LUTC)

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

	systemPrompt := composeSystemPrompt(cfg.BootstrapFile, agentName, prov, cfg.HiveMemoryMaxBytes)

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
			return composeSystemPrompt(cfg.BootstrapFile, refName, refreshed, cfg.HiveMemoryMaxBytes), nil
		})
	}
	log.Printf("adjutant-openai: bootstrapped as %s (model=%s, workspace=%s)", agentName, model, cfg.Workspace)

	for {
		if ctx.Err() != nil {
			log.Printf("adjutant-openai: shutting down")
			return 0
		}

		burst, err := watch.WaitOnce(ctx, cfg.SharkfinBin, cfg.WatchBurst, cfg.StateDir)
		if err != nil {
			if ctx.Err() != nil {
				log.Printf("adjutant-openai: shutting down during watch")
				return 0
			}
			log.Printf("adjutant-openai: watch error: %v", err)
			select {
			case <-ctx.Done():
				return 0
			case <-time.After(2 * time.Second):
			}
			continue
		}
		if burst == "" {
			continue
		}

		if _, err := runner.HandleBurst(ctx, burst); err != nil {
			if ctx.Err() != nil {
				log.Printf("adjutant-openai: shutting down during turn")
				return 0
			}
			log.Printf("adjutant-openai: turn error: %v", err)
		}
	}
}

func composeSystemPrompt(path, agentName string, prov hive.ProvisioningResponse, maxMemoryBytes int) string {
	base := loadBootstrapPrompt(path, agentName)
	formatted := hive.FormatProvisioning(prov, maxMemoryBytes)
	if formatted == "" {
		return base
	}
	return base + "\n\n---\n\n" + formatted
}

func loadBootstrapPrompt(path, agentName string) string {
	data, err := os.ReadFile(path)
	if err != nil || strings.TrimSpace(string(data)) == "" {
		return fmt.Sprintf("Agent identity: %s\n\n%s", agentName, defaultBootstrapPrompt)
	}
	return fmt.Sprintf("Agent identity: %s\n\n%s", agentName, strings.TrimSpace(string(data)))
}
