// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/runtimeswitch"
)

// Hive is told the runtimes the runner serves: its own in a per-runtime
// image, both under the combined image's supervisor.
func TestAppliedProfileRuntimes(t *testing.T) {
	for _, tc := range []struct {
		name, switchFile, want string
	}{
		{"split image", "", `["adjutant-native"]`},
		{"combined image", "/run/adjutant/runtime", `["adjutant-native","adjutant-acp"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(runtimeswitch.FileEnv, tc.switchFile)
			b, err := json.Marshal(appliedProfile(config.Config{ProfileRevision: 3}, ""))
			if err != nil {
				t.Fatal(err)
			}
			var got struct {
				Runtime  string          `json:"runtime"`
				Runtimes json.RawMessage `json:"runtimes"`
			}
			if err := json.Unmarshal(b, &got); err != nil {
				t.Fatal(err)
			}
			if got.Runtime != config.RuntimeName || string(got.Runtimes) != tc.want {
				t.Fatalf("report = %s, want runtime %q and runtimes %s", b, config.RuntimeName, tc.want)
			}
		})
	}
}
