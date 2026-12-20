// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/catalog"
	"github.com/Work-Fort/Adjutant/native/internal/config"
)

// completeHive records the body of the last push.
func completeHive(t *testing.T) (*httptest.Server, func() map[string]json.RawMessage) {
	t.Helper()
	var body map[string]json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body = nil
		_ = json.Unmarshal(b, &body)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	return srv, func() map[string]json.RawMessage { return body }
}

func manyModels(n int) []catalog.Model {
	out := make([]catalog.Model, n)
	for i := range out {
		out[i] = catalog.Model{ID: fmt.Sprintf("m-%04d", i)}
	}
	return out
}

func TestModelsPushComplete(t *testing.T) {
	cases := []struct {
		name     string
		models   []catalog.Model
		whole    bool
		max      int
		complete bool
	}{
		{"whole list", manyModels(3), true, 0, true},
		{"duplicates and invalid IDs do not cut", append(manyModels(3), catalog.Model{ID: "m-0001"}, catalog.Model{ID: "bad id"}), true, 0, true},
		{"cut by --max", manyModels(5), true, 3, false},
		{"cut by the default cap", manyModels(catalog.DefaultMaxModels + 1), true, 0, false},
		{"cut by the hard cap", manyModels(catalog.HardMaxModels + 1), true, 5000, false},
		{"provider list not whole", manyModels(3), false, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, got := completeHive(t)
			orig := discoverModelsFn
			discoverModelsFn = func(context.Context, config.Config) ([]catalog.Model, bool, error) {
				return tc.models, tc.whole, nil
			}
			defer func() { discoverModelsFn = orig }()
			cfg := config.Config{HiveURL: srv.URL}
			if err := modelsRound(context.Background(), cfg, "acct", true, false, tc.max, io.Discard); err != nil {
				t.Fatal(err)
			}
			raw, present := got()["complete"]
			if tc.complete && string(raw) != "true" {
				t.Fatalf("complete = %s, want true", raw)
			}
			if !tc.complete && present {
				t.Fatalf("complete sent: %s", raw)
			}
		})
	}
}

func TestKeeperPushComplete(t *testing.T) {
	for _, tc := range []struct {
		name   string
		models []catalog.Model
		whole  bool
		want   bool
	}{
		{"whole", manyModels(2), true, true},
		{"cut by the cap", manyModels(catalog.DefaultMaxModels + 5), true, false},
		{"not whole", manyModels(2), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, got := completeHive(t)
			orig := discoverModelsFn
			discoverModelsFn = func(context.Context, config.Config) ([]catalog.Model, bool, error) {
				return tc.models, tc.whole, nil
			}
			defer func() { discoverModelsFn = orig }()
			if _, err := pushPlanModels(context.Background(), config.Config{HiveURL: srv.URL}, "one", "plan-token"); err != nil {
				t.Fatal(err)
			}
			_, present := got()["complete"]
			if present != tc.want {
				t.Fatalf("complete present = %t, want %t", present, tc.want)
			}
		})
	}
}
