// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// rotationProvider plays a provider that accepts only the key "fresh-key". The
// key file holds "stale-key". rotate replaces it some time after a refusal.
type rotationProvider struct {
	t    *testing.T
	file string
	keys []string // of every request
}

func newRotationProvider(t *testing.T) *rotationProvider {
	saved := workerAuthRetryPoll
	workerAuthRetryPoll = 10 * time.Millisecond
	t.Cleanup(func() { workerAuthRetryPoll = saved })
	p := &rotationProvider{t: t, file: filepath.Join(t.TempDir(), "key")}
	p.put("stale-key")
	return p
}

func (p *rotationProvider) put(key string) {
	tmp := p.file + ".new"
	if err := os.WriteFile(tmp, []byte(key+"\n"), 0o600); err != nil {
		p.t.Error(err)
	}
	if err := os.Rename(tmp, p.file); err != nil {
		p.t.Error(err)
	}
}

func (p *rotationProvider) rotate(key string) {
	timer := time.AfterFunc(300*time.Millisecond, func() { p.put(key) })
	p.t.Cleanup(func() { timer.Stop() })
}

func (p *rotationProvider) env(provider, wait string) map[string]string {
	env := map[string]string{"ADJUTANT_PROVIDER": provider, "ADJUTANT_WORKER_AUTH_RETRY_WAIT": wait}
	if provider == "anthropic" {
		env["ADJUTANT_ANTHROPIC_API_KEY_FILE"] = p.file
	} else {
		env["ADJUTANT_OPENAI_API_KEY_FILE"] = p.file
	}
	return env
}

// refused answers a request with 401 unless its key is accepted.
func (p *rotationProvider) refused(w http.ResponseWriter, r *http.Request, accepted string) bool {
	key := r.Header.Get("X-Api-Key")
	if key == "" {
		key = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	}
	p.keys = append(p.keys, key)
	if key == accepted {
		return false
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set(answeredHeader, "1")
	body := `{"type":"error","error":{"type":"authentication_error","message":"invalid key"}}`
	w.Header().Set("Content-Length", fmt.Sprint(len(body)))
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = fmt.Fprint(w, body)
	return true
}

func (p *rotationProvider) requireWorker(w oneShotWorker, code int, logs string, wantCode int, wantLog string, wantKeys ...string) {
	p.t.Helper()
	if code != wantCode || !strings.Contains(lastLine(logs), wantLog) {
		p.t.Fatalf("exit code %d, want %d with %q; log:\n%s", code, wantCode, wantLog, logs)
	}
	if !slices.Equal(p.keys, wantKeys) {
		p.t.Errorf("requests with the keys %q, want %q", p.keys, wantKeys)
	}
	for _, key := range []string{"stale-key", "fresh-key", "rejected-key"} {
		if strings.Contains(logs, key) {
			p.t.Errorf("a key was logged:\n%s", logs)
		}
	}
}

var rotationProviders = []string{"openai-compatible", "anthropic"}

func TestWorkerAuthRefusalRetriesOnCredentialRotation(t *testing.T) {
	for _, provider := range rotationProviders {
		t.Run(provider, func(t *testing.T) {
			p := newRotationProvider(t)
			w, code, _, logs := runItemWorker(t, p.env(provider, "20s"), func(n int, setStep func(string), w http.ResponseWriter, r *http.Request) {
				if p.refused(w, r, "fresh-key") {
					p.rotate("fresh-key")
					return
				}
				setStep("stp_df_local_review")
			})
			p.requireWorker(w, code, logs, 0, handedIn, "stale-key", "fresh-key")
			if len(w.prompts) == 2 && w.prompts[0] != w.prompts[1] {
				t.Errorf("retried with the prompt %q, want the same as before", w.prompts[1])
			}
		})
	}
	// The refusal comes after a tool call: the turn goes on, it does not start over.
	t.Run("mid-turn", func(t *testing.T) {
		p := newRotationProvider(t)
		w, code, _, logs := runItemWorker(t, p.env("openai-compatible", "20s"), func(n int, setStep func(string), w http.ResponseWriter, r *http.Request) {
			switch n {
			case 1:
				p.refused(w, r, "stale-key")
				w.Header().Set(answeredHeader, "1")
				_, _ = fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"true\"}"}}]}}]}`)
			case 2:
				p.refused(w, r, "fresh-key")
				p.rotate("fresh-key")
			default:
				p.refused(w, r, "fresh-key")
				setStep("stp_df_local_review")
			}
		})
		p.requireWorker(w, code, logs, 0, handedIn, "stale-key", "stale-key", "fresh-key")
		if last := w.prompts[len(w.prompts)-1]; last != signInContinuePrompt {
			t.Errorf("retried with the prompt %q", last)
		}
	})
	// Every rotation is refused later: the retries of a worker are bounded.
	t.Run("at most twice", func(t *testing.T) {
		p := newRotationProvider(t)
		w, code, _, logs := runItemWorker(t, p.env("openai-compatible", "20s"), func(n int, _ func(string), w http.ResponseWriter, r *http.Request) {
			if n%2 == 1 { // a completed turn
				p.refused(w, r, p.current())
				return
			}
			p.refused(w, r, "")
			p.rotate(fmt.Sprintf("key-%d", n))
		})
		p.requireWorker(w, code, logs, 77, refusedLog, "stale-key", "stale-key", "key-2", "key-2", "key-4", "key-4")
	})
}

// current returns the key in the file.
func (p *rotationProvider) current() string {
	return strings.TrimSpace(readFile(p.t, p.file))
}

func TestWorkerAuthRefusalExits77WhenCredentialUnchanged(t *testing.T) {
	for _, provider := range rotationProviders {
		t.Run(provider, func(t *testing.T) {
			p := newRotationProvider(t)
			w, code, _, logs := runItemWorker(t, p.env(provider, "150ms"), func(_ int, _ func(string), w http.ResponseWriter, r *http.Request) {
				p.refused(w, r, "fresh-key")
			})
			p.requireWorker(w, code, logs, 77, refusedLog, "stale-key")
		})
	}
	// Without a file, or with the wait off, the worker exits at once.
	for name, env := range map[string]map[string]string{
		"inline key": {"ADJUTANT_PROVIDER": "openai-compatible", "ADJUTANT_OPENAI_API_KEY": "stale-key", "ADJUTANT_WORKER_AUTH_RETRY_WAIT": "1h"},
		"wait off":   nil,
	} {
		t.Run(name, func(t *testing.T) {
			p := newRotationProvider(t)
			if env == nil {
				env = p.env("openai-compatible", "0")
			}
			w, code, _, logs := runItemWorker(t, env, func(_ int, _ func(string), w http.ResponseWriter, r *http.Request) {
				p.refused(w, r, "fresh-key")
			})
			p.requireWorker(w, code, logs, 77, refusedLog, "stale-key")
			if strings.Contains(logs, "waiting at most") {
				t.Errorf("the worker waited:\n%s", logs)
			}
		})
	}
}

func TestWorkerAuthRefusalExits77WhenRotatedCredentialStillRejected(t *testing.T) {
	for _, provider := range rotationProviders {
		t.Run(provider, func(t *testing.T) {
			p := newRotationProvider(t)
			w, code, _, logs := runItemWorker(t, p.env(provider, "20s"), func(n int, _ func(string), w http.ResponseWriter, r *http.Request) {
				p.refused(w, r, "fresh-key")
				if n == 1 {
					p.rotate("rejected-key")
				}
			})
			p.requireWorker(w, code, logs, 77, refusedLog, "stale-key", "rejected-key")
		})
	}
}
