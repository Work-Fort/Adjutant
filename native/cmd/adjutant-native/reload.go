// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/drain"
	"github.com/Work-Fort/Adjutant/native/internal/hive"
	"github.com/Work-Fort/Adjutant/native/internal/loop"
	"github.com/Work-Fort/Adjutant/native/internal/profileboot"
	"github.com/Work-Fort/Adjutant/native/internal/runtimeswitch"
	"github.com/Work-Fort/Adjutant/native/internal/usagelog"
	"github.com/Work-Fort/Adjutant/native/internal/websearch"
)

// profileCheckTimeout bounds the Hive request before a turn.
const profileCheckTimeout = 5 * time.Second

// profileReloader applies a Hive profile saved with apply_immediately: false
// at the next turn boundary of a persistent runner. Hive bumps the
// profile_revision without replacing the VM; the runner applies what it can
// in place and keeps running on its profile otherwise. A nil profileReloader
// does nothing.
type profileReloader struct {
	// Fetch returns Hive's current profile (nil: none).
	Fetch func(ctx context.Context) (*config.Profile, error)
	// Applied returns the profile_revision the runner runs on.
	Applied func() int64
	// Apply switches to p, or returns why it cannot without a replacement. On
	// error the runner must still run on its applied profile.
	Apply func(ctx context.Context, p *config.Profile) error
	// Skipped tells Hive which profile the runner still runs on after Apply
	// refused a revision (nil: nobody is told). It is called once per skipped
	// revision and must not block.
	Skipped func(ctx context.Context)
	// Switch hands the agent to the runtime a profile names when this
	// runner does not serve it (handOff; nil: never). It returns true when
	// it handed over; Switched then reports true and the runner returns
	// runtimeswitch.ExitCode from run.
	Switch  func(runtime string) bool
	Timeout time.Duration
	Logf    func(string, ...any)

	skipped  int64  // revision that cannot be applied in place
	switched bool   // Switch handed the agent to the other runtime
	fetchErr string // last logged fetch failure
}

// Switched reports whether Check handed the agent to the other runtime; the
// runner then returns runtimeswitch.ExitCode from run.
func (r *profileReloader) Switched() bool {
	return r != nil && r.switched
}

// Check applies a new profile_revision, if Hive has one. It fails open: a
// Hive that cannot be reached never delays a turn by more than Timeout. It
// reports whether the runner switched to another profile.
func (r *profileReloader) Check(ctx context.Context) bool {
	if r == nil || r.switched {
		return false
	}
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = profileCheckTimeout
	}
	fetchCtx, cancel := context.WithTimeout(ctx, timeout)
	p, err := r.Fetch(fetchCtx)
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return false
		}
		if msg := profileboot.Sanitize(err); msg != r.fetchErr {
			r.fetchErr = msg
			r.Logf("checking Hive for a new profile failed; keeping profile_revision %d: %s", r.Applied(), msg)
		}
		return false
	}
	r.fetchErr = ""
	if p == nil || p.ProfileRevision <= 0 {
		return false
	}
	revision, applied := p.ProfileRevision, r.Applied()
	if revision == applied || revision == r.skipped {
		return false
	}
	if r.Switch != nil && r.Switch(p.Runtime) {
		r.switched = true
		return false
	}
	if err := r.Apply(ctx, p); err != nil {
		r.skipped = revision
		r.Logf("Hive profile_revision %d cannot be applied in place, keeping profile_revision %d: %s. It needs a Hive replacement (save the profile with apply_immediately: true, or POST /v1/agents/:id/replace)",
			revision, applied, profileboot.Sanitize(err))
		if r.Skipped != nil {
			r.Skipped(ctx)
		}
		return false
	}
	r.skipped = 0
	return true
}

// appliedProfile is what Hive is told the runner runs on.
func appliedProfile(cfg config.Config, model string) hive.AppliedProfile {
	return hive.AppliedProfile{
		AppliedProfileRevision: cfg.ProfileRevision,
		Runtime:                config.RuntimeName,
		Runtimes:               runtimeswitch.Served(os.Getenv, config.RuntimeName),
		Harness:                cfg.Harness,
		Model:                  model,
	}
}

// withProvider returns env with ADJUTANT_PROVIDER set to provider.
func withProvider(env []string, provider string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if strings.HasPrefix(kv, providerEnvPrefix) {
			continue
		}
		out = append(out, kv)
	}
	return append(out, providerEnvPrefix+provider)
}

const providerEnvPrefix = "ADJUTANT_PROVIDER="

// withBindings returns env with the tool binding variables replaced by
// bindingEnv (websearch.BindingsEnviron).
func withBindings(env, bindingEnv []string) []string {
	out := make([]string, 0, len(env)+len(bindingEnv))
	for _, kv := range env {
		if strings.HasPrefix(kv, websearch.BindingsEnv+"=") || strings.HasPrefix(kv, websearch.CredentialDirEnv+"=") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, bindingEnv...)
}

// newProfileReloader returns the reloader of a persistent runner that runs on
// a Hive profile, else nil. A reload rebuilds the client and keeps the
// conversation; it updates *cfg, *model and *bashEnv, and refreshes the tool
// bindings in bashEnv from Hive. Background jobs keep the environment they
// were started with.
func newProfileReloader(ctx context.Context, base config.Config, cfg *config.Config, model *string, bashEnv *[]string, bindings *toolBindings,
	runner *loop.Runner, usage *usagelog.Log, ctl *drain.Controller, publishMetadata func(), applied *hive.AppliedReporter, logf func(string, ...any)) *profileReloader {
	if cfg.HiveURL == "" || cfg.ProfileRevision <= 0 {
		return nil
	}
	return &profileReloader{
		Logf:    logf,
		Applied: func() int64 { return cfg.ProfileRevision },
		Fetch: func(ctx context.Context) (*config.Profile, error) {
			p, err := fetchProvisioning(ctx, base, 1, hive.ProvisioningQuery{Model: *model})
			return p.Profile, err
		},
		Apply: func(_ context.Context, p *config.Profile) error {
			next, nextModel, client, err := reloadConfig(base, p, *model)
			if err != nil {
				return err
			}
			env := withProvider(*bashEnv, next.Provider)
			if bindings != nil {
				bindings.Refresh(ctx, next)
				env = withBindings(env, bindings.Environ(next))
			}
			runner.Reconfigure(client, nextModel, next, env)
			usage.Retarget(next.Provider, next.Account, nextModel)
			*cfg, *model, *bashEnv = next, nextModel, env
			ctl.SetBoot(drain.Boot{ProfileRevision: next.ProfileRevision, Ready: true})
			publishMetadata()
			applied.Report(ctx, appliedProfile(next, nextModel))
			logf("now running on Hive profile_revision %d (account=%s, provider=%s, harness=%s, model=%s); the conversation is kept",
				next.ProfileRevision, next.Account, next.Provider, next.Harness, nextModel)
			return nil
		},
		Skipped: func(ctx context.Context) { applied.Resend(ctx, appliedProfile(*cfg, *model)) },
	}
}

// reloadConfig applies p to base for a running runner: same runtime, a valid
// profile, a mounted credential_ref and a client that can be built. model is
// kept when the profile and env name none.
func reloadConfig(base config.Config, p *config.Profile, model string) (config.Config, string, loop.Completer, error) {
	next, err := applyConfig(base, p)
	if err != nil {
		return next, "", nil, err
	}
	nextModel := next.OpenAIModel
	if nextModel == "" {
		nextModel = model
	}
	client, err := newCompleter(next)
	if err != nil {
		return next, "", nil, fmt.Errorf("llm client: %w", err)
	}
	return next, nextModel, client, nil
}

// withoutEnv returns env without the entries of key, and whether there were any.
// withHandoffProof returns a copy of env carrying the handoff writer proof.
func withHandoffProof(env []string, proof string) []string {
	out, _ := withoutEnv(env, hive.HandoffContextEnv)
	return append(out, hive.HandoffContextEnv+"="+proof)
}

func withoutEnv(env []string, key string) ([]string, bool) {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if strings.HasPrefix(kv, key+"=") {
			continue
		}
		out = append(out, kv)
	}
	return out, len(out) != len(env)
}
