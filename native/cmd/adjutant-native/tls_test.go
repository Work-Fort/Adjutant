// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/catalog"
	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/hive"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
	"github.com/Work-Fort/Adjutant/native/internal/tlstest"
)

// TestClientCATrust checks every client with a private CA configured: LLM
// clients also reach servers trusted by the system roots, while Hive clients
// (which send the Hive token) reach only servers trusted by the private CA.
// Response errors are ignored: only getting past the TLS handshake matters.
func TestClientCATrust(t *testing.T) {
	tlstest.WithSystemRoot(t, func(system *tlstest.Server) {
		private := tlstest.NewServer(t, "private")
		tlsCfg := config.TLSConfig{CAFile: private.CAFile}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		complete := func(harness string) func(string) error {
			return func(url string) error {
				c, err := newCompleter(config.Config{Harness: harness, OpenAIBaseURL: url, OpenAITLS: tlsCfg})
				if err != nil {
					return err
				}
				_, err = c.Complete(ctx, llm.ChatRequest{Model: "m", Messages: []llm.Message{{Role: "user", Content: "hi"}}})
				return err
			}
		}
		discover := func(harness string) func(string) error {
			return func(url string) error {
				_, _, err := discoverModels(ctx, config.Config{Harness: harness, OpenAIBaseURL: url, OpenAITLS: tlsCfg})
				return err
			}
		}

		for _, tc := range []struct {
			name         string
			call         func(url string) error
			trustsSystem bool
		}{
			{"openai completion", complete(config.HarnessOpenAILoop), true},
			{"responses completion", complete(config.HarnessResponsesLoop), true},
			{"anthropic completion", complete(config.HarnessAnthropicLoop), true},
			{"openai models", discover(config.HarnessOpenAILoop), true},
			{"anthropic models", discover(config.HarnessAnthropicLoop), true},
			{"hive provisioning", func(url string) error {
				_, err := hive.FetchProvisioning(ctx, url, "token", tlsCfg, 1, time.Millisecond, "")
				return err
			}, false},
			{"hive catalog push", func(url string) error {
				return hive.PushModels(ctx, url, "token", tlsCfg, "acct", []catalog.Model{{ID: "m"}}, false)
			}, false},
		} {
			before := private.Hits()
			if err := tc.call(private.URL); private.Hits() == before {
				t.Errorf("%s: did not reach server signed by configured CA: %v", tc.name, err)
			}
			before = system.Hits()
			err := tc.call(system.URL)
			if reached := system.Hits() > before; reached != tc.trustsSystem {
				t.Errorf("%s: reached server signed by system root = %v, want %v (err: %v)", tc.name, reached, tc.trustsSystem, err)
			}
		}
	})
}
