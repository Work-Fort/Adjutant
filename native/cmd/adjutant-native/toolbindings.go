// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"log"
	"sync/atomic"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/hive"
	"github.com/Work-Fort/Adjutant/native/internal/websearch"
)

// toolBindings holds the agent's Hive tool bindings, which the runner hands to
// the agent's tools (websearch) in their environment. They come with the
// provisioning response and, on a profile reload, from
// GET /v1/agents/me/tool-bindings.
type toolBindings struct {
	p atomic.Pointer[[]websearch.ToolBinding]
}

// Set replaces the bindings (nil: none, every bound tool fails closed).
func (t *toolBindings) Set(b []websearch.ToolBinding) { t.p.Store(&b) }

// Get returns the bindings.
func (t *toolBindings) Get() []websearch.ToolBinding {
	if b := t.p.Load(); b != nil {
		return *b
	}
	return nil
}

// Refresh gets the bindings from Hive. On an error it keeps the ones it has:
// a failed refresh does not take a tool account away, nor grant one.
func (t *toolBindings) Refresh(ctx context.Context, cfg config.Config) {
	if cfg.HiveURL == "" {
		return
	}
	b, err := hive.FetchToolBindings(ctx, cfg.HiveURL, cfg.HiveToken, cfg.HiveTLS, 1, cfg.HiveRetryInterval)
	if err != nil {
		log.Printf("hive: tool bindings refresh failed; keeping the %d binding(s) from before: %v", len(t.Get()), err)
		return
	}
	t.Set(b)
}

// Environ is the environment that hands the bindings to the tools: nothing
// without Hive (websearch then uses its fixed key paths).
func (t *toolBindings) Environ(cfg config.Config) []string {
	return websearch.BindingsEnviron(cfg.HiveURL != "", t.Get(), cfg.AuthShareDir)
}
