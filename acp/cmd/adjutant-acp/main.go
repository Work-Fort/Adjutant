// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"flag"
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

	fs := flag.NewFlagSet("adjutant-acp", flag.ContinueOnError)
	authKeeperFlag := fs.Bool("auth-keeper", false, "run single-writer OAuth credential keeper instead of ACP worker")
	if err := fs.Parse(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		log.Printf("adjutant-acp: flag error: %v", err)
		return 2
	}

	cfg, err := config.Load()
	if err != nil {
		log.Printf("adjutant-acp: config error: %v", err)
		return 1
	}
	if *authKeeperFlag {
		cfg.AuthKeeper = true
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	if cfg.AuthKeeper {
		return runAuthKeeper(ctx, cfg)
	}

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

	if _, err := syncWorkerCredentials(cfg); err != nil {
		log.Printf("adjutant-acp: shared credential sync failed: %v", err)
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
		if _, err := syncWorkerCredentials(cfg); err != nil {
			return fmt.Errorf("sync shared credentials: %w", err)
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

	sharkfinHandle := watch.ResolveHandle(agentName, cfg.SharkfinHandle, cfg.SharkfinHandleSet)
	if ctx.Err() == nil && watch.ClaimHandle(ctx, cfg.SharkfinBin, sharkfinHandle, log.Printf) {
		defer watch.ReleaseHandle(cfg.SharkfinBin, sharkfinHandle, log.Printf)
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

		changed, syncErr := syncWorkerCredentials(cfg)
		if syncErr != nil {
			log.Printf("adjutant-acp: shared credential refresh check failed: %v", syncErr)
		} else if changed && client != nil {
			log.Printf("adjutant-acp: shared credentials updated; restarting ACP session")
			closeSession()
		}

		for attempt := 0; attempt < 2; attempt++ {
			if err := ensureSession(); err != nil {
				if ctx.Err() != nil {
					return 0
				}
				log.Printf("adjutant-acp: session start failed: %v", err)
				closeSession()
				break
			}

			promptText := burst
			if !sentBootstrap {
				promptText = bootstrap + "\n\n---\n\nIncoming Sharkfin message burst:\n" + burst
			}

			turnCtx, cancel := context.WithTimeout(ctx, cfg.PromptTimeout)
			err = client.Prompt(turnCtx, sessionID, promptText)
			cancel()
			if err == nil {
				sentBootstrap = true
				break
			}
			if ctx.Err() != nil {
				log.Printf("adjutant-acp: shutting down during prompt")
				return 0
			}
			closeSession()

			if attempt == 0 && hasSharedCredentials(cfg) {
				log.Printf("adjutant-acp: prompt error with shared credentials (re-syncing and retrying once): %v", err)
				reSynced, retrySyncErr := syncWorkerCredentials(cfg)
				if retrySyncErr != nil {
					log.Printf("adjutant-acp: retry credential sync failed: %v", retrySyncErr)
				} else if !reSynced {
					select {
					case <-ctx.Done():
						return 0
					case <-time.After(2 * time.Second):
					}
					_, _ = syncWorkerCredentials(cfg)
				}
				continue
			}

			log.Printf("adjutant-acp: prompt error (resetting ACP session): %v", err)
			break
		}
	}
}

func hasSharedCredentials(cfg config.Config) bool {
	if (cfg.ACPMode == "claude" || cfg.ACPMode == "claude-agent-acp") && cfg.ClaudeCredentialsFile != "" && cfg.AnthropicAPIKey == "" {
		return true
	}
	return cfg.ACPMode == "agy" && cfg.GeminiTokenFile != ""
}

func runAuthKeeper(ctx context.Context, cfg config.Config) int {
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
		Interval:          cfg.AuthKeeperInterval,
		RefreshLead:       cfg.AuthKeeperRefreshLead,
		RefreshTimeout:    cfg.AuthKeeperRefreshTimeout,
		OutputMode:        cfg.AuthKeeperOutputMode,
		ClaudePrivatePath: claudePrivate,
		ClaudeOutputPath:  cfg.AuthKeeperClaudeOut,
		ClaudeBin:         claudeBin,
		ClaudeRefreshArgs: cfg.AuthKeeperClaudeArgs,
	})
	if err != nil {
		log.Printf("adjutant-acp: auth-keeper configuration error: %v", err)
		return 1
	}

	log.Printf("adjutant-acp: starting auth-keeper (bin=%q, interval=%s, refresh_lead=%s, mode=%04o, claude_out=%q)",
		claudeBin, cfg.AuthKeeperInterval, cfg.AuthKeeperRefreshLead, cfg.AuthKeeperOutputMode, cfg.AuthKeeperClaudeOut)
	if err := k.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		log.Printf("adjutant-acp: auth-keeper stopped with error: %v", err)
		return 1
	}
	log.Printf("adjutant-acp: auth-keeper shutting down")
	return 0
}

func syncWorkerCredentials(cfg config.Config) (bool, error) {
	changed := false
	if (cfg.ACPMode == "claude" || cfg.ACPMode == "claude-agent-acp") && cfg.ClaudeCredentialsFile != "" && cfg.AnthropicAPIKey == "" {
		dst := filepath.Join(cfg.ClaudeConfigDir, ".credentials.json")
		updated, err := auth.SyncFileAtomic(cfg.ClaudeCredentialsFile, dst, 0o600)
		if err != nil {
			return false, err
		}
		changed = changed || updated
	}
	if cfg.ACPMode == "agy" && cfg.GeminiTokenFile != "" {
		dst := filepath.Join(cfg.GeminiDir, "antigravity-cli", "antigravity-oauth-token")
		updated, err := auth.SyncFileAtomic(cfg.GeminiTokenFile, dst, 0o600)
		if err != nil {
			return false, err
		}
		changed = changed || updated
	}
	return changed, nil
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
