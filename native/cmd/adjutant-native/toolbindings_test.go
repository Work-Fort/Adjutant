// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	hivev1 "github.com/Work-Fort/Proto/gen/go/workfort/hive/v1"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/websearch"
)

func TestToolBindingsEnviron(t *testing.T) {
	var b toolBindings
	if env := b.Environ(config.Config{}); env != nil {
		t.Errorf("without Hive: %q", env)
	}
	cfg := config.Config{HiveURL: "https://hive.invalid", AuthShareDir: "/run/s"}
	if env := b.Environ(cfg); len(env) != 2 || env[0] != websearch.BindingsEnv+"={}" || env[1] != websearch.CredentialDirEnv+"=/run/s" {
		t.Errorf("no bindings: %q", env)
	}
	b.Set([]*hivev1.ToolBinding{{Tool: websearch.BraveToolID, ToolAccountId: "tac_1"}})
	if env := b.Environ(cfg); !strings.Contains(env[0], `"tool_account_id":"tac_1"`) {
		t.Errorf("bindings: %q", env)
	}
}

func TestToolBindingsRefresh(t *testing.T) {
	var fail atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() || r.URL.Path != "/v1/agents/me/tool-bindings" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"bindings":[{"tool":"web-search.brave","tool_account_id":"tac_new"}]}`))
	}))
	defer srv.Close()
	cfg := config.Config{HiveURL: srv.URL, HiveRetryInterval: time.Millisecond}
	var b toolBindings
	b.Set([]*hivev1.ToolBinding{{Tool: "web-search.brave", ToolAccountId: "tac_old"}})
	b.Refresh(context.Background(), cfg)
	if got := b.Get(); len(got) != 1 || got[0].GetToolAccountId() != "tac_new" {
		t.Fatalf("after refresh: %v", got)
	}
	fail.Store(true)
	b.Refresh(context.Background(), cfg)
	if got := b.Get(); len(got) != 1 || got[0].GetToolAccountId() != "tac_new" {
		t.Errorf("a failed refresh changed the bindings: %v", got)
	}
}

func TestWithBindings(t *testing.T) {
	env := []string{"A=1", websearch.BindingsEnv + "={}", "B=2", websearch.CredentialDirEnv + "=/old"}
	got := withBindings(env, []string{websearch.BindingsEnv + "=new", websearch.CredentialDirEnv + "=/new"})
	want := "A=1 B=2 " + websearch.BindingsEnv + "=new " + websearch.CredentialDirEnv + "=/new"
	if strings.Join(got, " ") != want {
		t.Errorf("got %q", got)
	}
	if got := withBindings(env, nil); strings.Join(got, " ") != "A=1 B=2" {
		t.Errorf("without Hive: %q", got)
	}
}
