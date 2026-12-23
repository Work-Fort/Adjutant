// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/acp/internal/acpclient"
)

func TestParseAgyModels(t *testing.T) {
	for _, tc := range []struct {
		name, out, want string
	}{
		{"ids only", "Fetching available models...\nAvailable models:\n  gemini-4-hydrogen\n  gemini-4-neon-low\n", "gemini-4-hydrogen=;gemini-4-neon-low="},
		{"ids and names", "Available models:\n  gemini-4-neon-low   Gemini 4 Neon (Low)\n* claude-opus-5-5 - Claude Opus 5.5 (current)\n", "gemini-4-neon-low=Gemini 4 Neon (Low);claude-opus-5-5=Claude Opus 5.5"},
		{"tabs and markers", "- gemini-4-hydrogen\t(default)\n- claude-sonnet-4@20250514\tClaude Sonnet 4\n", "gemini-4-hydrogen=;claude-sonnet-4@20250514=Claude Sonnet 4"},
		{"name in parentheses", "gemini-4-hydrogen (Gemini 4 Hydrogen)\n", "gemini-4-hydrogen=Gemini 4 Hydrogen"},
		{"json strings", `["gemini-4-hydrogen","gemini-4-neon"]`, "gemini-4-hydrogen=;gemini-4-neon="},
		{"json objects", `{"models":[{"id":"gemini-4-neon","displayName":"Gemini 4 Neon"},{"name":"gemini-4-hydrogen"}]}`, "gemini-4-neon=Gemini 4 Neon;gemini-4-hydrogen="},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseAgyModels([]byte(tc.out))
			if err != nil {
				t.Fatal(err)
			}
			var parts []string
			for _, m := range got {
				parts = append(parts, m.ID+"="+m.Name)
			}
			if s := strings.Join(parts, ";"); s != tc.want {
				t.Errorf("got %s, want %s", s, tc.want)
			}
		})
	}
}

// Any line that is not understood makes the whole list unreadable: a list
// that misses a model would retire it in Hive.
func TestParseAgyModelsRefusesWhatItDoesNotUnderstand(t *testing.T) {
	for _, out := range []string{
		"",
		"Fetching available models...\n",
		"No models available\n",
		"Available models:\n  Gemini 4 Neon (Low)\n",
		"Available models:\n  gemini-4-hydrogen\n  Gemini 4 Neon\n",
		"Available models:\n  gemini-4-hydrogen\nSigned in as someone\n",
		"Error: Please sign in to view available models. Launch the CLI without arguments to sign in.\n",
		`{"error":"x"}`,
		`[{"displayName":"Gemini 4 Neon"}]`,
		`[]`,
		"[not json",
	} {
		if got, err := parseAgyModels([]byte(out)); err == nil {
			t.Errorf("%q: read as %+v", out, got)
		}
	}
}

func agyCatalog() *fakeCatalog {
	h := newFakeCatalog()
	h.kinds["gina"] = modelsAgyKind
	return h
}

func agyReporter(h *fakeCatalog, out string, err error) (modelReporter, *[]string) {
	var asked []string
	return modelReporter{
		hive: h, keeper: true,
		ask: func(context.Context, []string) (acpclient.ProviderModels, error) {
			panic("claude-agent-acp asked for an Antigravity account")
		},
		agyModels: func(_ context.Context, account string) ([]byte, error) {
			asked = append(asked, account)
			return []byte(out), err
		},
		sizes: func(context.Context, []string) map[string]int { panic("sizes read for an Antigravity account") },
	}, &asked
}

func TestAgyModelsReportedForTheAccount(t *testing.T) {
	h := agyCatalog()
	r, asked := agyReporter(h, "Fetching available models...\nAvailable models:\n  gemini-4-neon-low  Gemini 4 Neon (Low)\n  gemini-4-hydrogen\n", nil)
	if err := r.round(context.Background(), "gina", true, false, io.Discard); err != nil {
		t.Fatal(err)
	}
	if strings.Join(*asked, ",") != "gina" {
		t.Fatalf("asked for %v", *asked)
	}
	if len(h.puts) != 1 || h.puts[0].Account != "gina" || !h.puts[0].Complete {
		t.Fatalf("puts %+v", h.puts)
	}
	b, _ := json.Marshal(h.puts[0].Models)
	want := `[{"id":"gemini-4-hydrogen"},{"id":"gemini-4-neon-low","display_name":"Gemini 4 Neon (Low)"}]`
	if string(b) != want {
		t.Errorf("sent %s, want %s", b, want)
	}
}

// Nothing is sent when agy fails or its output cannot be read, and the error
// does not repeat the output.
func TestAgyModelsNothingSentOnFailure(t *testing.T) {
	for _, tc := range []struct {
		name, out string
		err       error
	}{
		{"agy fails", "", errors.New("the program ended with exit code 1")},
		{"unreadable", "Available models:\n  gemini-4-hydrogen\nSigned in as user@example.com\n", nil},
		{"empty", "Fetching available models...\n", nil},
	} {
		h := agyCatalog()
		r, _ := agyReporter(h, tc.out, tc.err)
		err := r.round(context.Background(), "gina", true, false, io.Discard)
		if err == nil {
			t.Errorf("%s: no error", tc.name)
		} else if strings.Contains(err.Error(), "example.com") {
			t.Errorf("%s: the error repeats the output: %v", tc.name, err)
		}
		if len(h.puts) != 0 {
			t.Errorf("%s: sent %+v", tc.name, h.puts)
		}
	}
}

// Outside the sign-in keeper (`adjutant-acp models`), an Antigravity account
// is refused: only the keeper has its sign-in.
func TestAgyModelsOnlyFromTheSignInKeeper(t *testing.T) {
	h := agyCatalog()
	r, _ := agyReporter(h, "gemini-4-hydrogen\n", nil)
	r.agyModels = nil
	err := r.round(context.Background(), "gina", true, false, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "sign-in keeper") {
		t.Fatalf("got %v", err)
	}
	if len(h.puts) != 0 {
		t.Fatalf("sent %+v", h.puts)
	}
}
