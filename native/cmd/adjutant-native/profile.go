// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"log"
	"strings"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/drain"
	"github.com/Work-Fort/Adjutant/native/internal/hive"
	"github.com/Work-Fort/Adjutant/native/internal/profileboot"
	"github.com/Work-Fort/Adjutant/native/internal/runtimeswitch"
	"github.com/Work-Fort/Adjutant/native/internal/watch"
	"github.com/Work-Fort/Adjutant/native/internal/worker"
)

// fetchProvisioning gets the agent's provisioning. With a profile, the
// profile's runtime decides instead of the agent record's, unless
// ADJUTANT_EXPECTED_RUNTIME is set. A worker with a dispatch profile
// (cfg.Dispatched) only takes prompts and memory from Hive, so the agent
// record's runtime does not matter.
//
// q is the model the agent really runs; the zero value (before it is known)
// sends no parameter and Hive uses the profile's model.
func fetchProvisioning(ctx context.Context, cfg config.Config, attempts int, q hive.ProvisioningQuery) (hive.ProvisioningResponse, error) {
	prov, err := hive.FetchProvisioningFor(ctx, cfg.HiveURL, cfg.HiveToken, cfg.HiveTLS, attempts, cfg.HiveRetryInterval, q, cfg.ExpectedRuntimes...)
	applyHivePause(ctx, prov)
	if errors.Is(err, hive.ErrRuntimeMismatch) && (cfg.Dispatched || prov.Profile != nil && !cfg.ExpectedRuntimeSet) {
		err = nil
	}
	return prov, err
}

// dispatchProfile returns the profile Flow chose for a worker in
// ADJUTANT_DISPATCH_PROFILE_JSON, or nil without one. Only workers use it.
func dispatchProfile(cfg config.Config, worker bool, getenv func(string) string) (*config.Profile, error) {
	raw := getenv(config.DispatchProfileEnv)
	if !worker {
		if strings.TrimSpace(raw) != "" {
			log.Printf("adjutant-native: %s is ignored: only one-shot workers (FLOW_WORK_ITEM_ID) use it; the Hive profile applies", config.DispatchProfileEnv)
		}
		return nil, nil
	}
	return config.ParseDispatchProfile(raw, cfg.ExpectedRuntimes...)
}

// dispatchExitCode is the exit code of a worker whose dispatch profile cannot
// be used: worker.ExitSignIn if its secret is missing, else 2.
func dispatchExitCode(err error) int {
	if errors.Is(err, drain.ErrNoSignIn) || errors.Is(err, config.ErrNoKey) {
		return worker.ExitSignIn
	}
	return 2
}

// applyProfileOrWait applies the profile in prov to base. While that fails, it
// keeps trying with the latest profile from Hive. Without a profile, an
// invalid config returns a non-zero exit code. It also returns when ctx ends.
// onFailure is called after each failed attempt. When Hive names the other
// runtime of the combined image, it hands over and returns
// runtimeswitch.ExitCode.
func applyProfileOrWait(ctx context.Context, base config.Config, prov hive.ProvisioningResponse, ctl *drain.Controller, onFailure func(), logf func(string, ...any)) (config.Config, hive.ProvisioningResponse, int) {
	agentName := base.AgentName
	if prov.Agent.Name != "" {
		agentName = prov.Agent.Name
	}
	waiter := &profileboot.Waiter{
		Ctl:      ctl,
		StateDir: base.StateDir,
		Interval: base.ProfileRetryInterval,
		Logf:     logf,
		Poll: func(ctx context.Context) (int64, error) {
			p, err := fetchProvisioning(ctx, base, 1, hive.ProvisioningQuery{})
			if err != nil || p.Profile == nil {
				return 0, err
			}
			return p.Profile.ProfileRevision, nil
		},
	}
	handle := watch.ResolveHandle(agentName, base.SharkfinHandle, base.SharkfinHandleSet)
	if channel := profileboot.NoticeChannel(base.NoticeChannel, prov.Agent.ID, handle); channel != "" {
		waiter.Notify = func(ctx context.Context) error {
			p := prov.Profile
			return watch.SendMessage(ctx, base.SharkfinBin, channel,
				profileboot.NoticeText(agentName, p.Account, p.Harness, p.Model, p.ProfileRevision))
		}
	}

	for {
		if handOff(provisionedRuntime(prov)) {
			return base, prov, runtimeswitch.ExitCode
		}
		cfg, err := applyConfig(base, prov.Profile)
		if err == nil {
			return cfg, prov, 0
		}
		if prov.Profile == nil {
			log.Printf("adjutant-native: %v", err)
			return cfg, prov, configExitCode(err)
		}
		onFailure()
		waiter.Failed(ctx, prov.Profile.ProfileRevision, 0, err, profileboot.MaxCheckDelay)
		if ctx.Err() != nil {
			return cfg, prov, 0
		}
		latest, err := fetchProvisioning(ctx, base, 2, hive.ProvisioningQuery{})
		switch {
		case errors.Is(err, hive.ErrRuntimeMismatch):
			if handOff(provisionedRuntime(latest)) {
				return base, latest, runtimeswitch.ExitCode
			}
			log.Printf("adjutant-native: hive bootstrap failed: %v", err)
			return cfg, prov, 2
		case err != nil:
			log.Printf("adjutant-native: provisioning refresh failed: %v", err)
		default:
			prov = latest
			setWebhookAgentID(prov.Agent.ID)
		}
	}
}

// needsModelRefetch reports whether the provisioning in prov was composed for a
// model other than the one the agent runs. Without the echoed model (an older
// Hive), the agent record's model is what was assumed.
func needsModelRefetch(prov hive.ProvisioningResponse, model string) bool {
	if model == "" {
		return false
	}
	assumed := prov.Model
	if assumed == "" {
		assumed = prov.Agent.Model
	}
	return assumed != model
}

// memoryQuery leaves discovery to Hive unless the running configuration
// explicitly selects a window. Recompute at refresh after any live reload.
func memoryQuery(cfg config.Config, model string) hive.ProvisioningQuery {
	q := hive.ProvisioningQuery{Model: model}
	if cfg.ContextWindowSet {
		q.ContextWindow = cfg.ContextWindow
	}
	return q
}

func logMemory(stage string, cfg config.Config, q hive.ProvisioningQuery, p hive.ProvisioningResponse) {
	log.Printf("adjutant-native: hive provisioning: %s effective_context_window=%d query_context_window=%d %s", stage, cfg.ContextWindow, q.ContextWindow, p.LogLine())
}
