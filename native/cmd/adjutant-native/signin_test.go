// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const refusedLog = "the provider rejected the sign-in or API key; work item wi_1 was NOT handed in; exiting with code 77"

const limitLog = "the provider's rate limit or quota is used up; work item wi_1 was NOT handed in; exiting with code 80"

// failOn answers the given turn with an HTTP error. handIn hands the item in
// first.
func failOn(turn, status int, body string, handIn bool) onTurnFunc {
	return func(n int, setStep func(string), w http.ResponseWriter, _ *http.Request) {
		if n != turn {
			return
		}
		if handIn {
			setStep("stp_df_local_review")
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", strconv.Itoa(len(body))) // drops the caller's answer
		w.WriteHeader(status)
		_, _ = fmt.Fprint(w, body)
	}
}

func TestWorkerExitCodeOfRefusedKey(t *testing.T) {
	key := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(key, []byte("sk-ant-api-test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	providers := []struct {
		name                  string
		env                   map[string]string
		refused, limit, other string
	}{
		{"openai-compatible", map[string]string{"ADJUTANT_PROVIDER": "openai-compatible", "ADJUTANT_OPENAI_API_KEY_FILE": key},
			`{"error":{"message":"Incorrect API key provided: sk-LEAKED","code":"invalid_api_key"}}`,
			`{"error":{"message":"slow down","code":"rate_limit_exceeded"}}`,
			`{"error":{"message":"bad request"}}`},
		{"anthropic", map[string]string{"ADJUTANT_PROVIDER": "anthropic", "ADJUTANT_ANTHROPIC_API_KEY_FILE": key},
			`{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key sk-LEAKED"}}`,
			`{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`,
			`{"type":"error","error":{"type":"invalid_request_error","message":"bad request"}}`},
	}
	for _, p := range providers {
		for _, tc := range []struct {
			name        string
			onTurn      onTurnFunc
			code, turns int
			log         string
		}{
			{"refused", failOn(1, 401, p.refused, false), 77, 1, refusedLog},
			{"refused later", failOn(2, 401, p.refused, false), 77, 2, refusedLog},
			{"refused after the hand-in", failOn(1, 401, p.refused, true), 0, 1, handedIn},
			{"provider limit", failOn(1, 429, p.limit, false), 80, 1, limitLog},
			{"provider limit later", failOn(2, 429, p.limit, false), 80, 2, limitLog},
			{"provider limit after the hand-in", failOn(1, 429, p.limit, true), 0, 1, handedIn},
			{"other failure", failOn(1, 400, p.other, false), 1, 1, "turn failed; work item wi_1 was NOT handed in"},
		} {
			for mode, args := range map[string][]string{"work item": nil, "prompt file": {"--prompt-file", "-"}} {
				t.Run(p.name+"/"+tc.name+"/"+mode, func(t *testing.T) {
					w, code, _, logs := runWorkerArgs(t, args, p.env, tc.onTurn)
					if code != tc.code || len(w.prompts) != tc.turns {
						t.Fatalf("exit code %d after %d turns, want %d after %d; log:\n%s", code, len(w.prompts), tc.code, tc.turns, logs)
					}
					if last := lastLine(logs); !strings.Contains(last, tc.log) {
						t.Errorf("last log line %q, want %q", last, tc.log)
					}
					requireRecord(t, logs)
					if strings.Contains(logs, "sk-LEAKED") {
						t.Errorf("the key was logged:\n%s", logs)
					}
				})
			}
		}
	}
}

// Only Flow workers have the exit code of their own.
func TestOneShotPromptWithRefusedKeyExitsOne(t *testing.T) {
	_, code, _, logs := runWorkerArgs(t, []string{"--prompt-file", "-"}, map[string]string{"FLOW_WORK_ITEM_ID": ""}, failOn(1, 401, `{"error":{"message":"no"}}`, false))
	if code != 1 {
		t.Fatalf("exit code %d, want 1; log:\n%s", code, logs)
	}
}
