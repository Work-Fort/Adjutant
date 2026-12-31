// SPDX-License-Identifier: Apache-2.0

package cron

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/flowclient/flowtest"
	"github.com/Work-Fort/Adjutant/native/internal/toolsock"
)

func flowCLI(getenv func(string) string) func(args ...string) (int, string, string) {
	return func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		code := RunCLI(args, getenv, &out, &errOut)
		return code, out.String(), errOut.String()
	}
}

func TestFlowCLI(t *testing.T) {
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	cliNow = func() time.Time { return now }
	t.Cleanup(func() { cliNow = time.Now })
	s := flowtest.New(t)
	s.Token = "tok"
	// A runner socket path that does not exist: Flow mode must not need it.
	dir := t.TempDir()
	cli := flowCLI(s.Getenv(map[string]string{"ADJUTANT_STATE_DIR": dir}))

	if code, out, errOut := cli("list"); code != 0 || out != "no schedules\n" {
		t.Fatalf("empty list: %d %q %q", code, out, errOut)
	}
	code, out, errOut := cli("add", "--name", "triage", "--schedule", " 0  * * * * ", "--", "check", "the\nboard")
	if code != 0 || out != "sch_0001\n" || !strings.Contains(errOut, "Scheduled: 0 * * * * (UTC), first at") {
		t.Fatalf("add --schedule: %d %q %q", code, out, errOut)
	}
	if code, out, errOut := cli("add", "--every", "90m", "--", "b"); code != 0 || out != "sch_0002\n" || !strings.Contains(errOut, "every 1h30m") {
		t.Fatalf("add --every: %d %q %q", code, out, errOut)
	}
	if code, out, errOut := cli("add", "--in", "20m", "--", "c"); code != 0 || out != "sch_0003\n" ||
		!strings.Contains(errOut, "Scheduled once at 2030-01-01T00:20:00Z") {
		t.Fatalf("add --in: %d %q %q", code, out, errOut)
	}
	if code, out, errOut := cli("add", "--at", "2030-01-02T03:04:05+01:00", "--", "d"); code != 0 || out != "sch_0004\n" ||
		!strings.Contains(errOut, "Scheduled once at 2030-01-02T02:04:05Z") {
		t.Fatalf("add --at: %d %q %q", code, out, errOut)
	}
	want := []string{
		"map[cron_expr:0 * * * * enabled:true name:triage prompt:check the\nboard]",
		"map[enabled:true interval:5400s prompt:b]",
		"map[enabled:true prompt:c run_at:2030-01-01T00:20:00Z]",
		"map[enabled:true prompt:d run_at:2030-01-02T02:04:05Z]",
	}
	for i, b := range s.Bodies() {
		if got := fmt.Sprint(b); got != want[i] {
			t.Errorf("body %d = %q, want %q", i, got, want[i])
		}
	}

	// MinLead and usage errors never reach Flow.
	if code, _, errOut := cli("add", "--in", "30s", "--", "x"); code != 2 || !strings.Contains(errOut, "at least 1m") {
		t.Fatalf("--in 30s: %d %q", code, errOut)
	}
	if code, _, errOut := cli("add", "--at", "2030-01-01T00:00:30Z", "--", "x"); code != 2 || !strings.Contains(errOut, "at least 1m ahead") {
		t.Fatalf("--at: %d %q", code, errOut)
	}
	if n := len(s.Bodies()); n != 4 {
		t.Fatalf("%d creates", n)
	}

	// A one-time schedule that fired is disabled in Flow and hidden.
	s.AddSchedule(map[string]any{"id": "sch_old", "name": "", "agent_id": "a", "enabled": false, "prompt": "old",
		"run_at": "2029-01-01T00:00:00Z", "created_at": "2029-01-01T00:00:00Z", "updated_at": "2029-01-01T00:00:00Z"})
	code, out, _ = cli("list")
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if code != 0 || len(lines) != 5 || !strings.HasPrefix(lines[0], "ID") || strings.Contains(out, "sch_old") ||
		!strings.Contains(lines[1], "triage") || !strings.Contains(lines[1], "check the board") ||
		!strings.Contains(lines[3], "once") || !strings.Contains(lines[3], "2030-01-01T00:20:00Z") {
		t.Fatalf("list: %d\n%s", code, out)
	}
	for _, q := range s.Queries() {
		if q != "enabled=true" {
			t.Fatalf("query %q", q)
		}
	}

	if code, out, _ := cli("rm", "sch_0001"); code != 0 || out != "sch_0001 removed\n" {
		t.Fatalf("rm: %d %q", code, out)
	}
	if code, _, errOut := cli("rm", "sch_0001"); code != 1 || !strings.Contains(errOut, "no such schedule: sch_0001") {
		t.Fatalf("rm again: %d %q", code, errOut)
	}
	// Usage errors stay exit 2.
	if code, _, errOut := cli("add", "--every", "1h", "--", " "); code != 2 || !strings.Contains(errOut, "no prompt") {
		t.Fatalf("empty prompt: %d %q", code, errOut)
	}
	bad := flowCLI(s.Getenv(map[string]string{"FLOW_TOKEN": "wrong"}))
	if code, _, errOut := bad("list"); code != 1 || !strings.Contains(errOut, "401") {
		t.Fatalf("bad token: %d %q", code, errOut)
	}
	worker := flowCLI(s.Getenv(map[string]string{"FLOW_WORK_ITEM_ID": "wi_1"}))
	if code, _, errOut := worker("list"); code != 1 || !strings.Contains(errOut, "one-shot workers") {
		t.Fatalf("worker: %d %q", code, errOut)
	}
}

// Without FLOW_URL the runner's own schedules (cron.json) stay in use.
func TestFlowCLIFallsBackWithoutFlowURL(t *testing.T) {
	f := open(t, nil)
	getenv := func(k string) string { // not the default socket, where the runner of the machine listens
		return map[string]string{"ADJUTANT_STATE_DIR": f.dir, toolsock.EnvPath: filepath.Join(f.dir, "tools.sock")}[k]
	}
	if code, _, errOut := flowCLI(getenv)("list"); code != 1 || !strings.Contains(errOut, "unreachable") {
		t.Fatalf("without a runner: %d %q", code, errOut)
	}
}

func TestWarnLegacy(t *testing.T) {
	dir := t.TempDir()
	var logs []string
	logf := func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }
	WarnLegacy(dir, logf)
	_ = os.WriteFile(filepath.Join(dir, StateFile), []byte("[]"), 0o600)
	WarnLegacy(dir, logf)
	if len(logs) != 0 {
		t.Fatalf("logs = %q", logs)
	}
	_ = os.WriteFile(filepath.Join(dir, StateFile), []byte(`[{"id":"cron-1"}]`), 0o600)
	WarnLegacy(dir, logf)
	if len(logs) != 1 || !strings.Contains(logs[0], "1 local schedule(s)") {
		t.Fatalf("logs = %q", logs)
	}
}
