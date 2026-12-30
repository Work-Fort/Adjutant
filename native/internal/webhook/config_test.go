// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func noSecret(string) (string, error) { return "", errors.New("unexpected secret read") }

func TestLoadConfigDisabledByDefault(t *testing.T) {
	cfg, err := LoadConfig(env(nil), noSecret)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Enabled() || cfg.Key != nil || cfg.Timeout != DefaultTimeout || !slices.Equal(cfg.Events, KnownEvents) {
		t.Errorf("cfg = %+v", cfg)
	}
	if New(Options{Config: cfg}) != nil {
		t.Error("New returned an emitter without sinks")
	}
}

func TestLoadConfig(t *testing.T) {
	var readPath string
	cfg, err := LoadConfig(env(map[string]string{
		EnvURLs:       " https://a.example/hook , ,http://b.example:8080/x?y=1,",
		EnvEvents:     "agent.state_changed, agent.state_changed",
		EnvTimeout:    "750ms",
		EnvSecretFile: "/run/secret",
	}), func(p string) (string, error) { readPath = p; return "whsec_c2VjcmV0", nil })
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cfg.URLs, []string{"https://a.example/hook", "http://b.example:8080/x?y=1"}) {
		t.Errorf("URLs = %q", cfg.URLs)
	}
	if !slices.Equal(cfg.Events, []string{EventAgentStateChanged}) || cfg.Wants(EventTurnFinished) {
		t.Errorf("Events = %q", cfg.Events)
	}
	if cfg.Timeout != 750*time.Millisecond || string(cfg.Key) != "secret" || readPath != "/run/secret" {
		t.Errorf("cfg = %+v, read %q", cfg, readPath)
	}
}

func TestLoadConfigErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		env    map[string]string
		secret string
		want   string
	}{
		"scheme":        {env: map[string]string{EnvURLs: "ftp://a.example"}, want: "http or https"},
		"no host":       {env: map[string]string{EnvURLs: "https:///x"}, want: "no host"},
		"relative":      {env: map[string]string{EnvURLs: "a.example/x"}, want: "http or https"},
		"unknown event": {env: map[string]string{EnvEvents: "turn.started"}, want: "unknown event"},
		"timeout":       {env: map[string]string{EnvTimeout: "soon"}, want: "positive duration"},
		"zero timeout":  {env: map[string]string{EnvTimeout: "0s"}, want: "positive duration"},
		"bad secret":    {env: map[string]string{EnvSecretFile: "/s"}, secret: "whsec_not base64!", want: "whsec_"},
		"empty secret":  {env: map[string]string{EnvSecretFile: "/s"}, secret: "whsec_", want: "empty"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := LoadConfig(env(tc.env), func(string) (string, error) { return tc.secret, nil })
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if tc.secret != "" && strings.Contains(err.Error(), tc.secret) {
				t.Errorf("error repeats the secret: %v", err)
			}
		})
	}
	_, err := LoadConfig(env(map[string]string{EnvSecretFile: "/missing"}), func(string) (string, error) {
		return "", errors.New("read /missing: no such file")
	})
	if err == nil || !strings.Contains(err.Error(), EnvSecretFile) {
		t.Errorf("err = %v", err)
	}
}

func TestDecodeSecretWithoutPrefix(t *testing.T) {
	key, err := DecodeSecret("c2VjcmV0")
	if err != nil || string(key) != "secret" {
		t.Errorf("key %q, err %v", key, err)
	}
}

func TestProjectNameNeverAPath(t *testing.T) {
	for in, want := range map[string]string{
		"":                       "",
		"/":                      "",
		".":                      "",
		"/workspace":             "workspace",
		"/home/u/src/adjutant/":  "adjutant",
		"/srv/my repo (2)":       "my-repo--2",
		"relative/dir/Proj.v2_x": "Proj.v2_x",
		"/a/../..":               "",
	} {
		if got := ProjectName(in); got != want {
			t.Errorf("ProjectName(%q) = %q, want %q", in, got, want)
		}
		if strings.Contains(ProjectName(in), "/") {
			t.Errorf("ProjectName(%q) has a slash", in)
		}
	}
}

func TestDefaultLabels(t *testing.T) {
	got := DefaultLabels("adjutant-dev", "/home/agent/workspace/adjutant", "wi_1", "ins_2",
		FlowAttribution{WorkerRunID: " run_3 ", TeamID: "team_4\n", ProjectID: "proj_5"})
	want := map[string]string{"agent": "adjutant-dev", "project": "adjutant", "work_item": "wi_1", "flow_instance": "ins_2",
		"flow_worker_run": "run_3", "flow_team_id": "team_4", "flow_project_id": "proj_5"}
	if len(got) != len(want) {
		t.Fatalf("labels = %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("labels[%s] = %q, want %q", k, got[k], v)
		}
	}
	if got := DefaultLabels("", "/", "", "", FlowAttribution{WorkerRunID: " "}); len(got) != 0 {
		t.Errorf("labels = %v", got)
	}
}

func TestFlowAttributionFromEnv(t *testing.T) {
	env := map[string]string{"FLOW_WORKER_RUN_ID": "run_1", "FLOW_TEAM_ID": "team_1", "FLOW_PROJECT_ID": "proj_1"}
	getenv := func(k string) string { return env[k] }
	if got, want := FlowAttributionFromEnv(getenv), (FlowAttribution{"run_1", "team_1", "proj_1"}); got != want {
		t.Errorf("attribution %+v, want %+v", got, want)
	}

	// Each label is left out on its own (older Flow), never backfilled.
	delete(env, "FLOW_TEAM_ID")
	got := DefaultLabels("a", "/w/adjutant", "wi_1", "ins_1", FlowAttributionFromEnv(getenv))
	if v, ok := got[LabelFlowTeamID]; ok || got[LabelFlowWorkerRun] != "run_1" || got[LabelFlowProjectID] != "proj_1" {
		t.Errorf("labels %v (flow_team_id %q)", got, v)
	}
}
