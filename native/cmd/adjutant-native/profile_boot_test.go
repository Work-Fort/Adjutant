// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/cron"
	"github.com/Work-Fort/Adjutant/native/internal/jobs"
)

type bootStatus struct {
	State    string `json:"state"`
	Revision int64  `json:"profile_revision"`
	Ready    bool   `json:"ready"`
	Error    string `json:"error"`
}

func (h *daemonHarness) status() bootStatus {
	h.t.Helper()
	code, out, errOut := drainCLI("--status", "--json")
	var s bootStatus
	if err := json.Unmarshal([]byte(out), &s); code != 0 || err != nil {
		h.t.Fatalf("status: code=%d out=%q err=%q", code, out, errOut)
	}
	return s
}

func TestReadyWithoutProfile(t *testing.T) {
	h := startDaemon(t, nil)
	if s := h.status(); s != (bootStatus{State: "running", Ready: true}) {
		t.Fatalf("status %+v", s)
	}
}

// An unusable profile keeps the runner up and answering until Hive has a
// corrected one.
func TestUnusableProfileRecovers(t *testing.T) {
	const good = `{"account":"a","runtime":"adjutant-native","harness":"openai-loop","provider":"openai-compatible","model":"m2","credential_ref":"key","profile_revision":6}`
	for _, tc := range []struct{ name, profile, want string }{
		{"wrong runtime", `{"runtime":"adjutant-acp","harness":"agy","provider":"google","model":"m","profile_revision":5}`, `runtime "adjutant-acp"`},
		{"missing secret", strings.NewReplacer(`"key"`, `"nope"`, ":6}", ":5}").Replace(good), `credential_ref "nope"`},
		{"credentials in URL", `{"runtime":"adjutant-native","provider":"openai-compatible","model":"m","base_url":"http://user:hunter2@h:x","profile_revision":5}`, "base URL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			profile := tc.profile
			hive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/agents/me/provisioning" {
					http.NotFound(w, r)
					return
				}
				mu.Lock()
				defer mu.Unlock()
				// The profile decides, not the runtime of the agent record.
				fmt.Fprintf(w, `{"agent":{"id":"widget-lead","name":"x","runtime":"acp"},"profile":%s}`, profile)
			}))
			defer hive.Close()
			secrets, notices := t.TempDir(), filepath.Join(t.TempDir(), "notices")
			if err := os.WriteFile(filepath.Join(secrets, "key"), []byte("k"), 0o600); err != nil {
				t.Fatal(err)
			}
			h := newDaemon(t, map[string]string{
				"HIVE_URL": hive.URL, "HIVE_TOKEN": "", "ADJUTANT_EXPECTED_RUNTIME": "",
				"ADJUTANT_SECRETS_DIR": secrets, "ADJUTANT_PROFILE_RETRY_INTERVAL": "50ms", "ADJUTANT_NOTICE_CHANNEL": "",
			})
			script := "#!/usr/bin/env bash\nif [ \"$1\" = send ]; then { echo \"to $2\"; cat; echo; } >> '" + notices + "'; exit 0; fi\n" +
				strings.TrimPrefix(fakeSharkfin, "#!/usr/bin/env bash\n")
			if err := os.WriteFile(os.Getenv("ADJUTANT_SHARKFIN_BIN"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			h.start()
			h.waitFor("error", func() bool { return h.status().Error != "" })
			if s := h.status(); s.Ready || s.Revision != 0 || !strings.Contains(s.Error, tc.want) || strings.Contains(s.Error, "hunter2") {
				t.Fatalf("status %+v, want error %q", s, tc.want)
			}
			var out, errOut strings.Builder
			if code := jobs.RunCLI([]string{"--", "true"}, os.Getenv, &out, &errOut); code == 0 || !strings.Contains(errOut.String(), "still starting") {
				t.Fatalf("job before the profile works: code=%d out=%q err=%q", code, out.String(), errOut.String())
			}
			errOut.Reset()
			if code := cron.RunCLI([]string{"list"}, os.Getenv, &out, &errOut); code == 0 || !strings.Contains(errOut.String(), "still starting") {
				t.Fatalf("schedules before the profile works: code=%d err=%q", code, errOut.String())
			}
			h.requireDrainStarted() // an idle runner may already be drained
			h.waitStatus("drained")
			h.requireDrain("running", "--cancel")

			mu.Lock()
			profile = good
			mu.Unlock()
			h.waitFor("recovery", func() bool { return h.status().Ready })
			if s := h.status(); s.Revision != 6 || s.Error != "" {
				t.Fatalf("status %+v", s)
			}
			errOut.Reset()
			if code := cron.RunCLI([]string{"list"}, os.Getenv, &out, &errOut); code != 0 {
				t.Fatalf("schedules after recovery: code=%d err=%q", code, errOut.String())
			}
			if code := jobs.RunCLI([]string{"--", "true"}, os.Getenv, &out, &errOut); code != 0 {
				t.Fatalf("job after recovery: code=%d err=%q", code, errOut.String())
			}
			data, err := os.ReadFile(notices)
			if err != nil || strings.Count(string(data), "to widget\n") != 1 || strings.Contains(string(data), "nope") {
				t.Fatalf("notices %q err=%v", data, err)
			}
		})
	}
}
