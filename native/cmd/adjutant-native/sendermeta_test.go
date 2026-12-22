// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/watch"
)

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// bashToolCall answers with a call of the bash tool.
func bashToolCall(w http.ResponseWriter, command string) {
	args, _ := json.Marshal(map[string]string{"command": command})
	call, _ := json.Marshal(string(args))
	w.Header().Set(answeredHeader, "1")
	_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"bash","arguments":%s}}]}}]}`, call)
}

// A worker cannot publish metadata on its shared Sharkfin identity, so its
// bash commands get a file with it, which the Sharkfin CLI puts on each message.
func TestWorkerExportsSenderMetadataFile(t *testing.T) {
	var out string
	w, code, _, logs := runItemWorker(t, nil, func(n int, setStep func(string), rw http.ResponseWriter, _ *http.Request) {
		switch n {
		case 1:
			out = filepath.Join(filepath.Dir(os.Getenv("ADJUTANT_STATE_DIR")), "meta.out")
			bashToolCall(rw, `{ printf '%s\n' "$SHARKFIN_SENDER_METADATA_FILE"; cat "$SHARKFIN_SENDER_METADATA_FILE"; } > `+shellQuote(out))
		case 2:
			setStep("stp_df_local_review")
		}
	})
	if code != 0 || !strings.Contains(lastLine(logs), handedIn) {
		t.Fatalf("exit code %d after %d turns; log:\n%s", code, len(w.prompts), logs)
	}
	path, body, _ := strings.Cut(readFile(t, out), "\n")
	if want := filepath.Join(w.dir, "state", watch.SenderMetadataFile); path != want {
		t.Errorf("%s = %q, want %q", watch.SenderMetadataEnv, path, want)
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("%v in %q", err, body)
	}
	if m["runtime"] != "adjutant-native" || m["model"] != "m" || m["requested_model"] != "m" || m["provider"] == "" || m["harness"] == "" || m["label"] != m["harness"]+" · m" {
		t.Errorf("metadata %v", m)
	}
	allowed := map[string]bool{"runtime": true, "harness": true, "harness_version": true, "model": true, "requested_model": true, "provider": true, "adjutant_version": true, "label": true, "account": true}
	for key, value := range m {
		if value == "" || !allowed[key] {
			t.Errorf("empty %s", key)
		}
	}
	if _, ok := m["harness_version"]; ok {
		t.Errorf("harness_version %v", m)
	}
	if strings.Contains(body, "null") {
		t.Errorf("null in %s", body)
	}
}

// Persistent agents publish with "sharkfin metadata set" and do not get the file.
func TestDaemonHasNoSenderMetadataFile(t *testing.T) {
	t.Setenv(watch.SenderMetadataEnv, "")
	_ = os.Unsetenv(watch.SenderMetadataEnv)
	h := startDaemon(t, nil)
	h.deliverFrom("1.msg", "x", 1, "kazw", "user", "@tester ENV-TOOL")
	h.waitFor("bash env", func() bool {
		_, err := os.Stat(filepath.Join(h.state, "bash.env"))
		return err == nil
	})
	h.waitFor("turn", func() bool { return h.turnsDone() == 1 })
	env := readFile(t, filepath.Join(h.state, "bash.env"))
	if !strings.Contains(env, "ADJUTANT_PROVIDER=") {
		t.Fatalf("not the bash environment:\n%s", env)
	}
	if strings.Contains(env, watch.SenderMetadataEnv) {
		t.Errorf("%s exported to a persistent agent", watch.SenderMetadataEnv)
	}
	if _, err := os.Stat(filepath.Join(h.state, watch.SenderMetadataFile)); err == nil {
		t.Errorf("%s written by a persistent agent", watch.SenderMetadataFile)
	}
}
