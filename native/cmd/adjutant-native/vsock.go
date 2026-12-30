// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os/signal"
	"strings"
	"syscall"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/hive"
	"github.com/Work-Fort/Adjutant/native/internal/loop"
)

// newVsockCompleter builds the LLM client of a vsock run; tests replace it.
var newVsockCompleter = newCompleter

// runVsockPrompt runs one standalone --prompt-file turn over the vsock
// transport. config.CheckVsockRun has passed. The run has no side effect
// outside the guest but its one vsock endpoint: no network settings, Flow
// hold, devices, livez, drain socket, workspace sync, Git setup, Hive,
// Sharkfin, usage log, prompt_done hook or webhook. The agent's tools still
// run in the workspace.
func runVsockPrompt(promptFile string, stdin io.Reader, stdout io.Writer) int {
	prompt, err := readPromptInput(promptFile, stdin)
	if err != nil {
		log.Printf("adjutant-native: read prompt-file failed: %v", err)
		return 1
	}
	cfg, err := config.Load()
	if err != nil {
		log.Printf("adjutant-native: config error: %v", err)
		return 2
	}
	model := cfg.OpenAIModel
	if model == "" {
		log.Printf("adjutant-native: no model configured via ADJUTANT_NATIVE_MODEL (or ADJUTANT_OPENAI_MODEL)")
		return 2
	}
	client, err := newVsockCompleter(cfg)
	if err != nil {
		log.Printf("adjutant-native: llm client init failed: %v", err)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	system := composeSystemPrompt(cfg.BootstrapFile, !cfg.BootstrapFileSet, cfg.AgentName, hive.ProvisioningResponse{}, hive.MemoryBudget{})
	runner := loop.NewRunner(client, model, system, cfg, []string{"ADJUTANT_PROVIDER=" + cfg.Provider}, nil)
	log.Printf("adjutant-native: running one-shot prompt over vsock as %s (harness=%s, model=%s, workspace=%s, bytes=%d)", cfg.AgentName, cfg.Harness, model, cfg.Workspace, len(prompt))
	reply, err := runner.HandleBurst(ctx, prompt)
	if err != nil {
		if errors.Is(err, context.Canceled) && ctx.Err() != nil {
			log.Printf("adjutant-native: shutdown signal received; one-shot turn cancelled")
		} else {
			log.Printf("adjutant-native: one-shot turn failed: %v", err)
		}
		return 1
	}
	if trimmed := strings.TrimSpace(reply); trimmed != "" {
		_, _ = fmt.Fprintln(stdout, trimmed)
	}
	return 0
}
