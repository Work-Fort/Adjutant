// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/watch"
)

func (h *daemonHarness) metadata() string { return readFile(h.t, h.stateLog+".metadata") }

func metadataLine(harness, model, provider string) string {
	return accountMetadataLine("", harness, model, provider)
}

// accountMetadataLine is metadataLine with the account in use ("" = unknown).
func accountMetadataLine(account, harness, model, provider string) string {
	acct := "null"
	if account != "" {
		acct = fmt.Sprintf("%q", account)
	}
	return fmt.Sprintf(`{"account":%s,"adjutant_version":"v-test","harness":%q,"harness_version":null,"hold_target":null,"label":%q,"model":%q,"profile_revision":null,"provider":%q,"requested_model":%q,"resolved_model":null,"runtime":"adjutant-native"}`+"\n",
		acct, harness, harness+" · "+model, model, provider, model)
}

const metadataWithoutModel = `{"account":null,"adjutant_version":"v-test","harness":null,"harness_version":null,"hold_target":null,"label":null,"model":null,"profile_revision":null,"provider":null,"requested_model":null,"resolved_model":null,"runtime":"adjutant-native"}` + "\n"

func setVersion(t *testing.T) {
	saved := version
	version = "v-test"
	t.Cleanup(func() { version = saved })
}

// The Hive account name is published; keys, endpoints and credential refs are not.
func TestModelMetadataHasNothingPrivate(t *testing.T) {
	setVersion(t)
	for _, tc := range []struct{ harness, provider string }{
		{config.HarnessOpenAILoop, config.ProviderOpenAICompatible},
		{config.HarnessOpenAILoop, config.ProviderGoogle},
		{config.HarnessAnthropicLoop, config.ProviderAnthropic},
		{config.HarnessResponsesLoop, config.ProviderOpenAIChatGPT},
	} {
		got := modelMetadata(config.Config{
			Harness: tc.harness, Provider: tc.provider, OpenAIBaseURL: "https://llm.example.invalid/v1",
			OpenAIAPIKey: "secret", Account: "claude-work", CredentialRef: "ref",
		}, "m")
		want := watch.Metadata{Account: "claude-work", Runtime: "adjutant-native", Harness: tc.harness, Model: "m", RequestedModel: "m", Provider: tc.provider, AdjutantVersion: "v-test"}
		if got != want {
			t.Errorf("got %+v, want %+v", got, want)
		}
	}
}

func TestMetadataIsPublishedOnceAtBoot(t *testing.T) {
	setVersion(t)
	h := startDaemon(t, nil)
	want := metadataLine("openai-loop", "m", "openai-compatible")
	h.waitFor("metadata", func() bool { return h.metadata() == want })
	h.deliver("1.msg", "hi")
	h.waitFor("turn", func() bool { return readFile(t, h.hookLog) != "" })
	h.sigterm(5 * time.Second)
	if got := h.metadata(); got != want {
		t.Fatalf("metadata %s", got)
	}
}

func TestMetadataFailureIsRetriedBeforeTheNextTurn(t *testing.T) {
	setVersion(t)
	h := newDaemon(t, nil)
	fail := h.stateLog + ".fail"
	if err := os.WriteFile(fail, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	h.start()
	line := metadataLine("openai-loop", "m", "openai-compatible")
	h.waitFor("metadata", func() bool { return h.metadata() == line })
	time.Sleep(200 * time.Millisecond) // the fake logs the call before it fails
	if err := os.Remove(fail); err != nil {
		t.Fatal(err)
	}
	h.deliver("1.msg", "hi")
	h.waitFor("turn", func() bool { return readFile(t, h.hookLog) != "" })
	if got := h.metadata(); got != line+line {
		t.Fatalf("metadata %s", got)
	}
	h.sigterm(5 * time.Second)
}

// The model of a profile that cannot be used is never shown, and what an
// earlier run published is removed.
func TestMetadataWithUnusableProfile(t *testing.T) {
	setVersion(t)
	var fixed atomic.Bool
	hive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/agents/me/provisioning" {
			http.NotFound(w, r)
			return
		}
		ref, revision := "nope", 5
		if fixed.Load() {
			ref, revision = "key", 6
		}
		fmt.Fprintf(w, `{"agent":{"id":"x","name":"x"},"profile":{"account":"private","runtime":"adjutant-native","harness":"openai-loop","provider":"openai-compatible","model":"m%d","credential_ref":%q,"profile_revision":%d}}`, revision, ref, revision)
	}))
	defer hive.Close()
	secrets := t.TempDir()
	if err := os.WriteFile(filepath.Join(secrets, "key"), []byte("k"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := startDaemon(t, map[string]string{
		"HIVE_URL": hive.URL, "HIVE_TOKEN": "", "ADJUTANT_EXPECTED_RUNTIME": "", "ADJUTANT_SECRETS_DIR": secrets,
		"ADJUTANT_PROFILE_RETRY_INTERVAL": "50ms", "ADJUTANT_NOTICE_CHANNEL": "none",
	})
	h.waitFor("removed metadata", func() bool { return h.metadata() == metadataWithoutModel })
	fixed.Store(true)
	// The revision of the applied Hive profile, as a string.
	want := metadataWithoutModel + strings.Replace(accountMetadataLine("private", "openai-loop", "m6", "openai-compatible"), `"profile_revision":null`, `"profile_revision":"6"`, 1)
	h.waitFor("metadata", func() bool { return h.metadata() == want })
	h.sigterm(5 * time.Second)
}

func TestNoMetadataForOneShotRun(t *testing.T) {
	h := newDaemon(t, nil)
	if code := run([]string{"--prompt-file", "-"}, strings.NewReader("hi"), &strings.Builder{}); code != 0 {
		t.Fatalf("exit code %d", code)
	}
	if got := h.metadata(); got != "" {
		t.Fatalf("metadata %s", got)
	}
}

func TestSenderConfiguredTargetIsNotEvidence(t *testing.T) {
	raw := modelMetadata(config.Config{}, "gpt-5.5").SenderJSON()
	if !strings.Contains(raw, `"model":"gpt-5.5"`) || !strings.Contains(raw, `"requested_model":"gpt-5.5"`) || strings.Contains(raw, `"resolved_model"`) {
		t.Fatal(raw)
	}
}

func TestSenderAccountFromProfile(t *testing.T) {
	raw := modelMetadata(config.Config{Account: "claude-work"}, "m").SenderJSON()
	if !strings.Contains(raw, `"account":"claude-work"`) {
		t.Fatal(raw)
	}
	// Unknown: left out of messages, never an empty value.
	if raw := modelMetadata(config.Config{}, "m").SenderJSON(); strings.Contains(raw, "account") {
		t.Fatal(raw)
	}
}

// A persistent agent publishes its hold target in presence next to the
// account; an invalid one is cleared with null.
func TestMetadataHoldTargetInPresence(t *testing.T) {
	setVersion(t)
	for target, want := range map[string]string{"agent:adjutant-lead": `"hold_target":"agent:adjutant-lead"`, "worker:*": `"hold_target":null`, "": `"hold_target":null`} {
		h := startDaemon(t, map[string]string{"FLOW_HOLD_TARGET": target})
		h.waitFor("metadata", func() bool { return strings.Contains(h.metadata(), `"runtime"`) })
		h.sigterm(5 * time.Second)
		if got := h.metadata(); !strings.Contains(got, want) || strings.Count(got, "\n") != 1 {
			t.Errorf("%q: %s", target, got)
		}
	}
}
