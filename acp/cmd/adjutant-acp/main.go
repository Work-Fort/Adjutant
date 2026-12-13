// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/acpclient"
	"github.com/Work-Fort/Adjutant/acp/internal/auth"
	"github.com/Work-Fort/Adjutant/acp/internal/config"
	"github.com/Work-Fort/Adjutant/acp/internal/hive"
	"github.com/Work-Fort/Adjutant/acp/internal/watch"
	"github.com/Work-Fort/Adjutant/acp/internal/workspace"
)

const defaultBootstrapPrompt = `You are a WorkFort agent running inside a container environment.
Use bash and installed CLI utilities (such as sharkfin, hive, git, mise, jq, and curl) directly.
Always reply to Sharkfin messages before starting work, and never print or commit secret keys or credentials.`

func main() {
	os.Exit(run())
}

func run() int {
	log.SetFlags(log.LstdFlags | log.LUTC)

	cfg, err := config.Load()
	if err != nil {
		log.Printf("adjutant-acp: config error: %v", err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	agentName := cfg.AgentName
	var prov hive.ProvisioningResponse
	if cfg.HiveURL != "" {
		prov, err = hive.FetchProvisioning(ctx, cfg.HiveURL, cfg.HiveToken, cfg.HiveTLS, cfg.HiveRetryAttempts, cfg.HiveRetryInterval, cfg.ExpectedRuntime)
		if err != nil {
			log.Printf("adjutant-acp: hive bootstrap failed: %v", err)
			if errors.Is(err, hive.ErrRuntimeMismatch) {
				return 2
			}
			return 1
		}
		if prov.Agent.Name != "" {
			agentName = prov.Agent.Name
		}
	}

	if info, err := os.Stat(cfg.ACPBin); err != nil || info.IsDir() {
		log.Printf("adjutant-acp: ACP binary %q missing or not a file (mount it or set ADJUTANT_ACP_BIN): %v", cfg.ACPBin, err)
		return 1
	}

	if err := auth.WaitForReady(ctx, cfg.AuthSentinel, cfg.AuthPollInterval, func() {
		if cfg.ACPMode == "claude" || cfg.ACPMode == "claude-agent-acp" {
			if cfg.ClaudeCredentialsFile != "" {
				log.Printf("adjutant-acp: pending-auth — waiting for shared Claude credentials at %s", cfg.AuthSentinel)
			} else {
				log.Printf("adjutant-acp: pending-auth — waiting for %s (run: CLAUDE_CONFIG_DIR=%s claude /login, or set ANTHROPIC_API_KEY_FILE)", cfg.AuthSentinel, cfg.ClaudeConfigDir)
			}
		} else if cfg.GeminiTokenFile != "" {
			log.Printf("adjutant-acp: pending-auth — waiting for shared Antigravity credentials at %s", cfg.AuthSentinel)
		} else {
			log.Printf("adjutant-acp: pending-auth — waiting for %s (run: DBUS_SESSION_BUS_ADDRESS=unix:path=/nonexistent %s acp --login --gemini-dir %s)", cfg.AuthSentinel, cfg.ACPBin, cfg.GeminiDir)
		}
	}); err != nil {
		log.Printf("adjutant-acp: auth gate interrupted: %v", err)
		return 0
	}

	if err := syncCredentialLinks(cfg); err != nil {
		log.Printf("adjutant-acp: shared credential link setup failed: %v", err)
		return 1
	}

	if err := workspace.Sync(ctx, cfg.Workspace, cfg.GitRepo, cfg.GitBranch, cfg.StateDir, cfg.GitSSHKeyFile, cfg.GitTokenFile); err != nil {
		log.Printf("adjutant-acp: workspace sync failed: %v", err)
		return 1
	}

	gitEnv, err := workspace.GitEnv(cfg.StateDir, cfg.GitSSHKeyFile, cfg.GitTokenFile)
	if err != nil {
		log.Printf("adjutant-acp: git env setup failed: %v", err)
		return 1
	}

	procEnv := append([]string{}, gitEnv...)
	if cfg.ACPMode == "claude" || cfg.ACPMode == "claude-agent-acp" {
		if err := os.MkdirAll(cfg.ClaudeConfigDir, 0o700); err != nil {
			log.Printf("adjutant-acp: claude config dir error: %v", err)
			return 1
		}
		procEnv = append(procEnv, "CLAUDE_CONFIG_DIR="+cfg.ClaudeConfigDir)
		if cfg.ClaudeCodeExecutable != "" {
			procEnv = append(procEnv, "CLAUDE_CODE_EXECUTABLE="+cfg.ClaudeCodeExecutable)
		}
		if cfg.AnthropicAPIKey != "" {
			procEnv = append(procEnv, "ANTHROPIC_API_KEY="+cfg.AnthropicAPIKey)
		}
	}

	bootstrap := composeBootstrapPrompt(cfg.BootstrapFile, agentName, prov, cfg.HiveMemoryMaxBytes)
	log.Printf("adjutant-acp: bootstrapped as %s (bin=%s, mode=%s, workspace=%s)", agentName, cfg.ACPBin, cfg.ACPMode, cfg.Workspace)

	var client *acpclient.Client
	var sessionID string
	sentBootstrap := false
	sessionStarts := 0

	closeSession := func() {
		if client != nil {
			_ = client.Close()
			client = nil
			sessionID = ""
			sentBootstrap = false
		}
	}
	defer closeSession()

	ensureSession := func() error {
		if client != nil && sessionID != "" {
			return nil
		}
		if sessionStarts > 0 && cfg.HiveURL != "" {
			refreshed, refErr := hive.FetchProvisioning(ctx, cfg.HiveURL, cfg.HiveToken, cfg.HiveTLS, 2, cfg.HiveRetryInterval, cfg.ExpectedRuntime)
			if refErr != nil {
				log.Printf("adjutant-acp: provisioning refresh failed on session restart: %v", refErr)
			} else {
				refName := cfg.AgentName
				if refreshed.Agent.Name != "" {
					refName = refreshed.Agent.Name
				}
				bootstrap = composeBootstrapPrompt(cfg.BootstrapFile, refName, refreshed, cfg.HiveMemoryMaxBytes)
			}
		}
		if err := syncCredentialLinks(cfg); err != nil {
			return fmt.Errorf("sync shared credential links: %w", err)
		}
		c, err := acpclient.Start(cfg.ACPBin, cfg.ACPArgs, cfg.Workspace, procEnv)
		if err != nil {
			return err
		}
		initCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if err := c.Initialize(initCtx); err != nil {
			_ = c.Close()
			return err
		}
		sid, err := c.NewSession(initCtx, cfg.Workspace)
		if err != nil {
			_ = c.Close()
			return err
		}
		client = c
		sessionID = sid
		sentBootstrap = false
		sessionStarts++
		return nil
	}

	for {
		if ctx.Err() != nil {
			log.Printf("adjutant-acp: shutting down")
			return 0
		}

		burst, err := watch.WaitOnce(ctx, cfg.SharkfinBin, cfg.WatchBurst, cfg.StateDir)
		if err != nil {
			if ctx.Err() != nil {
				log.Printf("adjutant-acp: shutting down during watch")
				return 0
			}
			log.Printf("adjutant-acp: watch error: %v", err)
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

		if err := ensureSession(); err != nil {
			if ctx.Err() != nil {
				return 0
			}
			log.Printf("adjutant-acp: session start failed: %v", err)
			closeSession()
			continue
		}

		promptText := burst
		if !sentBootstrap {
			promptText = bootstrap + "\n\n---\n\nIncoming Sharkfin message burst:\n" + burst
		}

		turnCtx, cancel := context.WithTimeout(ctx, cfg.PromptTimeout)
		err = client.Prompt(turnCtx, sessionID, promptText)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				log.Printf("adjutant-acp: shutting down during prompt")
				return 0
			}
			log.Printf("adjutant-acp: prompt error (resetting ACP session): %v", err)
			closeSession()
			continue
		}
		sentBootstrap = true
	}
}

func syncCredentialLinks(cfg config.Config) error {
	if (cfg.ACPMode == "claude" || cfg.ACPMode == "claude-agent-acp") && cfg.ClaudeCredentialsFile != "" && cfg.AnthropicAPIKey == "" {
		dst := filepath.Join(cfg.ClaudeConfigDir, ".credentials.json")
		if err := ensureSymlink(cfg.ClaudeCredentialsFile, dst); err != nil {
			return err
		}
	}
	if cfg.ACPMode == "agy" && cfg.GeminiTokenFile != "" {
		dst := filepath.Join(cfg.GeminiDir, "antigravity-cli", "antigravity-oauth-token")
		if err := ensureSymlink(cfg.GeminiTokenFile, dst); err != nil {
			return err
		}
	}
	return nil
}

func ensureSymlink(src, dst string) error {
	cleanSrc := filepath.Clean(src)
	cleanDst := filepath.Clean(dst)
	if cleanSrc == cleanDst {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(cleanDst), 0o700); err != nil {
		return err
	}
	if existing, err := os.Readlink(cleanDst); err == nil && existing == src {
		return nil
	}
	if _, err := os.Lstat(cleanDst); err == nil {
		if err := os.Remove(cleanDst); err != nil {
			return err
		}
	}
	return os.Symlink(src, cleanDst)
}

func composeBootstrapPrompt(path, agentName string, prov hive.ProvisioningResponse, maxMemoryBytes int) string {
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
