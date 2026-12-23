// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/workrecord"
)

const recordPrefix = "adjutant-acp: worker: record: "

// recordLines returns the lines of the record in a log.
func recordLines(logs string) []string {
	var out []string
	for _, l := range strings.Split(logs, "\n") {
		if _, text, ok := strings.Cut(l, recordPrefix); ok {
			out = append(out, text)
		}
	}
	return out
}

// requireRecord checks that the end part was printed once, before the last line.
func requireRecord(t *testing.T, logs string) {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(logs), "\n")
	last := lines[len(lines)-1]
	if strings.Count(logs, workrecord.StartLine) != 1 || strings.Count(logs, workrecord.EndLine) != 1 || strings.Contains(last, recordPrefix) {
		t.Fatalf("want one record before the last line; log:\n%s", logs)
	}
}

func requireLines(t *testing.T, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestWorkerPrintsRecord(t *testing.T) {
	code, _, logs := runWorkerE2E(t, newWorkerHarness(t, "work", nil))
	if code != 0 {
		t.Fatalf("exit code %d; log:\n%s", code, logs)
	}
	requireRecord(t, logs)
	requireLines(t, recordLines(logs),
		`command failed, exit code 3: curl -H "X-Api-Key: [redacted]" x; exit 3`,
		"git push accepted: branch feat/widget, commit 2222222",
		workrecord.StartLine,
		"final message:",
		"| Pushed with [redacted], all tests pass.",
		workrecord.EndLine)
	if strings.Contains(logs, "SECRET-OUTPUT") || strings.Contains(logs, "sk-ant-api-test") {
		t.Errorf("secret in the log:\n%s", logs)
	}
}

func TestWorkerRecordCanBeTurnedOff(t *testing.T) {
	code, _, logs := runWorkerE2E(t, newWorkerHarness(t, "work", map[string]string{"ADJUTANT_WORKER_RECORD": "0"}))
	if code != 0 || strings.Contains(logs, "record") {
		t.Fatalf("exit code %d; log:\n%s", code, logs)
	}
}

// Flow keeps everything a worker prints, so no output may have what the agent
// wrote without the filter.
func TestWorkerOutputHasNoSecrets(t *testing.T) {
	const secret = "Xq7Lm2Rt9Kp4Wz8Nc3"
	for _, on := range []string{"1", "0"} {
		path := filepath.Join(t.TempDir(), "output")
		file, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		stdout, stderr := os.Stdout, os.Stderr
		os.Stdout, os.Stderr = file, file
		code, _, logs := runWorkerE2E(t, newWorkerHarness(t, "work", map[string]string{"ADJUTANT_WORKER_RECORD": on, "FAKE_SECRET": secret}))
		os.Stdout, os.Stderr = stdout, stderr
		log.SetOutput(os.Stderr)
		_ = file.Close()
		output := readLog(t, path)
		if code != 0 || !strings.Contains(output, `Unexpected case: {"text":"the password is [redacted]"} [redacted]`) {
			t.Errorf("record %s: exit code %d; output:\n%s", on, code, output)
		}
		if all := output + logs; strings.Contains(all, secret) || strings.Contains(all, "sk-ant-api-test") {
			t.Errorf("record %s: secret in the output:\n%s", on, all)
		}
		if said := strings.Contains(logs, "| The password is [redacted]. Pushed with"); said != (on == "1") {
			t.Errorf("record %s: log:\n%s", on, logs)
		}
	}
}

func TestAgentLog(t *testing.T) {
	var out bytes.Buffer
	l := &agentLog{w: &out, record: workrecord.New(workrecord.Options{Off: true})}
	for _, p := range []string{"a\n\nTOK", "EN=abc", "def\n", strings.Repeat("x", maxAgentLine), "TOKEN=abc", "\nb\nthe end"} {
		if n, err := l.Write([]byte(p)); n != len(p) || err != nil {
			t.Errorf("Write: %d, %v", n, err)
		}
	}
	l.Flush()
	l.Flush()
	if want := "a\n\nTOKEN=[redacted]\n(a line of the agent's log with more than 64 KiB was left out)\nb\nthe end\n"; out.String() != want {
		t.Errorf("%q", out.String())
	}
}

func TestWorkerRecordFailureKeepsExitCode(t *testing.T) {
	saved := redactRecord
	redactRecord = func(string) string { panic("boom") }
	defer func() { redactRecord = saved }()
	code, _, logs := runWorkerE2E(t, newWorkerHarness(t, "work", nil))
	if code != 0 || !strings.Contains(logs, recordPrefix+"the record could not be written") || !strings.HasSuffix(strings.TrimSpace(logs), handedInLog) || strings.Contains(logs, "boom") {
		t.Fatalf("exit code %d; log:\n%s", code, logs)
	}
	code, _, logs = runWorkerE2E(t, newWorkerHarness(t, "error", nil))
	if code != 77 {
		t.Fatalf("exit code %d; log:\n%s", code, logs)
	}
}

func TestWorkerRecordWithoutWorkItem(t *testing.T) {
	code, _, logs := runWorkerE2E(t, newWorkerHarness(t, "ok", map[string]string{"FAKE_FLOW_FAIL": "1"}))
	if code != 1 {
		t.Fatalf("exit code %d; log:\n%s", code, logs)
	}
	requireRecord(t, logs)
}

// timedLog notes when a text was written.
type timedLog struct {
	mu   sync.Mutex
	buf  bytes.Buffer
	text string
	at   chan time.Time
}

func (l *timedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if bytes.Contains(p, []byte(l.text)) {
		l.at <- time.Now()
	}
	return l.buf.Write(p)
}

// Flow stops the worker in the middle of a turn. The record must be out before
// the runner waits for an agent that does not react.
func TestWorkerRecordOnSIGTERMWithStubbornAgent(t *testing.T) {
	h := newWorkerHarness(t, "stubborn", nil)
	sigterm := make(chan os.Signal, 1)
	signal.Notify(sigterm, syscall.SIGTERM)
	defer signal.Stop(sigterm)
	signalled := make(chan time.Time, 1)
	go func() {
		<-sigterm
		signalled <- time.Now()
	}()
	out := &timedLog{text: workrecord.EndLine, at: make(chan time.Time, 1)}
	log.SetOutput(out)
	defer log.SetOutput(os.Stderr)

	code := make(chan int, 1)
	go func() { code <- runWithArgs(t, "--work-item", "wi_e2e") }()
	var printed time.Time
	select {
	case printed = <-out.at:
	case <-time.After(20 * time.Second):
		t.Error("no record")
	}
	select {
	case c := <-code:
		t.Errorf("the worker (exit code %d) did not wait for the agent, so this test shows nothing", c)
		code <- c
	default:
	}
	pid, err := strconv.Atoi(strings.TrimSpace(readLog(t, h.promptLog+".pid")))
	if err != nil {
		t.Fatal(err)
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	if c := <-code; c != 0 {
		t.Errorf("exit code %d", c)
	}
	if d := printed.Sub(<-signalled); d > time.Second {
		t.Errorf("printed %s after the signal", d)
	}
	logs := out.buf.String()
	requireRecord(t, logs)
	requireLines(t, recordLines(logs)[2:],
		"git push, result unknown (it had not ended): branch feat/late, commit unknown",
		workrecord.StartLine,
		"last text the agent wrote:",
		"| Pushed with [redacted], all tests pass.",
		workrecord.EndLine)
}

// readUpdates feeds session updates to a reader and returns the live entries
// and the end part.
func readUpdates(t *testing.T, updates ...string) []string {
	t.Helper()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)
	record := workrecord.New(workrecord.Options{Prefix: recordPrefix})
	reader := newUpdateReader(context.Background(), record)
	record.TurnStarted()
	for _, u := range updates {
		params := `{"sessionId":"s1","update":` + u + `}`
		if !json.Valid([]byte(params)) {
			t.Fatalf("invalid test data: %s", u)
		}
		reader.read(json.RawMessage(params))
	}
	record.TurnEnded(true)
	record.Finish()
	return recordLines(buf.String())
}

// The updates in the next tests were recorded from the real programs, which
// talked to a fake model, and shortened.

func TestReadsClaudeUpdates(t *testing.T) {
	output := filepath.Join(t.TempDir(), "b1.output")
	if err := os.WriteFile(output, []byte("To x\n ! [rejected]        a -> a (fetch first)\nerror: failed to push some refs to 'x'\n\n[exited with code 1]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := readUpdates(t,
		`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"working on it"},"messageId":"m1"}`,
		`{"_meta":{"claudeCode":{"toolName":"Bash"}},"toolCallId":"t1","sessionUpdate":"tool_call","name":"Bash","status":"pending","title":"Terminal","kind":"execute","content":[]}`,
		`{"_meta":{"jetbrains":{"air":{"version":1,"commandTitle":"x"}}},"toolCallId":"t1","sessionUpdate":"tool_call_update","rawInput":{"command":"echo hi; exit 3","description":"x"},"title":"echo hi; exit 3","content":[{"type":"content","content":{"type":"text","text":"x"}}]}`,
		"{\"toolCallId\":\"t1\",\"sessionUpdate\":\"tool_call_update\",\"status\":\"failed\",\"content\":[{\"type\":\"content\",\"content\":{\"type\":\"text\",\"text\":\"```\\nExit code 3\\nhi\\n```\"}}]}",
		`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"\n\n> **Warning:** from the program"},"_meta":{"claudeCode":{"kind":"informational","level":"warning"}}}`,
		// Refused by git, but the pipe succeeds.
		`{"toolCallId":"t2","sessionUpdate":"tool_call","name":"Bash","status":"pending","title":"Terminal","kind":"execute","content":[]}`,
		`{"toolCallId":"t2","sessionUpdate":"tool_call_update","rawInput":{"command":"git push origin nope 2>&1 | tail -5"}}`,
		"{\"toolCallId\":\"t2\",\"sessionUpdate\":\"tool_call_update\",\"status\":\"completed\",\"content\":[{\"type\":\"content\",\"content\":{\"type\":\"text\",\"text\":\"```console\\nerror: src refspec nope does not match any\\nerror: failed to push some refs to 'origin'\\n```\"}}]}",
		// In the background.
		`{"toolCallId":"t3","sessionUpdate":"tool_call","name":"Bash","status":"pending","title":"Terminal","kind":"execute","content":[]}`,
		`{"toolCallId":"t3","sessionUpdate":"tool_call_update","rawInput":{"command":"git push origin a","run_in_background":true}}`,
		`{"sessionUpdate":"async_task_spawned","asyncTaskId":"b1","name":"x","taskType":"shell","toolCallId":"t3"}`,
		`{"sessionUpdate":"async_task_progress","asyncTaskId":"b1","outputFilePath":"`+output+`"}`,
		`{"_meta":{"jetbrains":{"air":{"asyncTasks":{"backgrounded":true}}}},"toolCallId":"t3","sessionUpdate":"tool_call_update","status":"completed","content":[{"type":"content","content":{"type":"text","text":"Command running in background with ID: b1."}}]}`,
		// A subagent, whose first report has the input.
		`{"_meta":{"claudeCode":{"toolName":"Agent"}},"toolCallId":"t4","sessionUpdate":"tool_call","name":"Agent","status":"pending","title":"Task","kind":"think","content":[]}`,
		`{"_meta":{"claudeCode":{"toolName":"Bash","parentToolUseId":"t4"}},"toolCallId":"t5","sessionUpdate":"tool_call","name":"Bash","rawInput":{"command":"echo sub; exit 4"},"status":"pending","title":"echo sub; exit 4","kind":"execute"}`,
		"{\"toolCallId\":\"t5\",\"sessionUpdate\":\"tool_call_update\",\"status\":\"failed\",\"content\":[{\"type\":\"content\",\"content\":{\"type\":\"text\",\"text\":\"```\\nExit code 4\\nsub\\n```\"}}]}",
		`{"toolCallId":"t4","sessionUpdate":"tool_call_update","status":"completed","content":[]}`,
		`{"sessionUpdate":"async_task_state_update","asyncTaskId":"b1","state":"failed"}`,
		// Not allowed to run.
		`{"toolCallId":"t6","sessionUpdate":"tool_call","name":"Bash","status":"pending","title":"Terminal","kind":"execute","content":[]}`,
		`{"toolCallId":"t6","sessionUpdate":"tool_call_update","rawInput":{"command":"reboot"}}`,
		`{"toolCallId":"t6","sessionUpdate":"tool_call_update","status":"failed","content":[{"type":"content","content":{"type":"text","text":"The user doesn't want to proceed with this tool use."}}]}`,
		`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"All "},"messageId":"m2"}`,
		// A subagent in the background does not interrupt the message.
		`{"_meta":{"claudeCode":{"toolName":"Bash","parentToolUseId":"t4"}},"toolCallId":"t7","sessionUpdate":"tool_call","name":"Bash","rawInput":{"command":"true"},"status":"pending","kind":"execute"}`,
		`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"done."},"messageId":"m2"}`,
	)
	requireLines(t, got,
		"command failed, exit code 3: echo hi; exit 3",
		"git push refused: branch nope, commit unknown",
		"git: error: src refspec nope does not match any",
		"git: error: failed to push some refs to 'origin'",
		"command failed, exit code 4: echo sub; exit 4",
		"git push refused: branch a, commit unknown",
		"git: ! [rejected]        a -> a (fetch first)",
		"git: error: failed to push some refs to 'x'",
		"command failed, exit code unknown: reboot",
		workrecord.StartLine, "final message:", "| All done.", workrecord.EndLine)
}

// claude's Bash tool sends no exit code for a command that succeeded, so a
// quiet push is known by its completion.
func TestReadsClaudeQuietPush(t *testing.T) {
	got := readUpdates(t,
		`{"_meta":{"claudeCode":{"toolName":"Bash"}},"toolCallId":"q1","sessionUpdate":"tool_call","name":"Bash","status":"pending","title":"Terminal","kind":"execute","content":[]}`,
		`{"toolCallId":"q1","sessionUpdate":"tool_call_update","rawInput":{"command":"git push -q origin a"}}`,
		`{"toolCallId":"q1","sessionUpdate":"tool_call_update","status":"completed","content":[]}`,
		// Another agent's command without a code stays unknown.
		`{"toolCallId":"q2","sessionUpdate":"tool_call","name":"Bash","status":"pending","kind":"execute","rawInput":{"command":"git push -q origin b"}}`,
		`{"toolCallId":"q2","sessionUpdate":"tool_call_update","status":"completed","content":[]}`,
	)
	requireLines(t, got,
		"git push accepted (exit code 0, no output from git): branch a, commit unknown",
		"git push result unknown (no answer from git in the output): branch b, commit unknown",
		workrecord.StartLine, "no final message: the agent wrote no text", workrecord.EndLine)
}

func TestReadsAgyUpdates(t *testing.T) {
	got := readUpdates(t,
		`{"sessionUpdate":"tool_call","toolCallId":"a1","name":"run_command","args":{"CommandLine":"echo hi; exit 3"},"status":"in_progress","kind":"execute","title":"echo hi; exit 3","rawInput":{"CommandLine":"echo hi; exit 3"}}`,
		`{"sessionUpdate":"tool_call_update","toolCallId":"a1","name":"run_command","args":{"CommandLine":"echo hi; exit 3"},"status":"pending","kind":"execute","rawInput":{"CommandLine":"echo hi; exit 3"}}`,
		`{"sessionUpdate":"tool_call_update","toolCallId":"a1","status":"completed","kind":"execute","rawInput":{"CommandLine":"echo hi; exit 3"},"rawOutput":{"output":"Command exited with code 3.\n\nCommand output:\nhi\r\n","exit_code":3},"content":[{"type":"content","content":{"type":"text","text":"Command exited with code 3.\n\nCommand output:\nhi\r\n"}}]}`,
		// Goes on in the background while another one runs.
		`{"sessionUpdate":"tool_call","toolCallId":"a2","name":"run_command","status":"in_progress","kind":"execute","rawInput":{"CommandLine":"git push origin a"}}`,
		`{"sessionUpdate":"tool_call","toolCallId":"a3","name":"run_command","status":"in_progress","kind":"execute","rawInput":{"CommandLine":"true"}}`,
		`{"sessionUpdate":"tool_call_update","toolCallId":"a3","status":"completed","kind":"execute","rawInput":{"CommandLine":"true"},"rawOutput":{"output":"Command exited with code 0.\n\nNo output from the command.","exit_code":0}}`,
		`{"sessionUpdate":"tool_call_update","toolCallId":"a2","status":"completed","kind":"execute","rawInput":{"CommandLine":"git push origin a"},"rawOutput":{"output":"Duration: 3s\nCommand exited with code 0.\n\nCommand output:\nTo x\r\n   1111111..2222222  a -> a\r\n","exit_code":0}}`,
		// Refused at once: there is only one report.
		`{"sessionUpdate":"tool_call","toolCallId":"a4","name":"run_command","args":{"CommandLine":"ls"},"status":"failed","kind":"execute","title":"ls","rawInput":{"CommandLine":"ls"},"rawOutput":"invalid arguments","content":[{"type":"content","content":{"type":"text","text":"invalid arguments"}}]}`,
		`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"\n\nAll done."},"messageId":"step-7"}`,
	)
	requireLines(t, got,
		"command failed, exit code 3: echo hi; exit 3",
		"git push accepted: branch a, commit 2222222",
		"command failed, exit code unknown: ls",
		workrecord.StartLine, "final message:", "| All done.", workrecord.EndLine)
}

func TestReadsOtherUpdates(t *testing.T) {
	got := readUpdates(t,
		`{"sessionUpdate":"tool_call","toolCallId":"x","title":"build","kind":"execute","status":"pending"}`,
		`{"sessionUpdate":"tool_call_update","toolCallId":"x","status":"failed"}`,
		`{"sessionUpdate":"tool_call","toolCallId":"y","title":"edit","kind":"edit","status":"failed","rawInput":{"command":"create"}}`,
		`{"sessionUpdate":"tool_call","toolCallId":"z","kind":"execute","status":"failed","rawInput":{"command":["a"]},"rawOutput":[1],"content":"?","_meta":[]}`,
		`{"sessionUpdate":"agent_message_chunk","content":7}`,
		`7`,
	)
	requireLines(t, got,
		"command failed, exit code unknown: (command unknown)",
		"command failed, exit code unknown: (command unknown)",
		workrecord.StartLine, "No git push was run", "no final message: the agent wrote no text", workrecord.EndLine)
}
