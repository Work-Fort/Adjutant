// SPDX-License-Identifier: Apache-2.0

package check

import (
	"bytes"
	"testing"
)

// Flow depends on these values.
func TestContract(t *testing.T) {
	for result, code := range map[Result]int{
		"ok": 0, "failed": 1, "sign_in_rejected": 77, "model_not_found": 78,
		"unreachable": 79, "limit_reached": 80, "tool_missing": 81, "timeout": 82,
	} {
		if got := result.ExitCode(); got != code {
			t.Errorf("%s: exit code %d, want %d", result, got, code)
		}
	}
	var out bytes.Buffer
	Report{Result: OK, Provider: "google", Harness: "agy", Model: "m"}.Write(&out)
	if want := `{"result":"ok","provider":"google","harness":"agy","model":"m"}` + "\n"; out.String() != want {
		t.Errorf("report %q, want %q", out.String(), want)
	}
}

func TestRequested(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{[]string{"--check", "--bogus"}, true},
		{[]string{"-check"}, true},
		{[]string{"--check-timeout", "5s"}, false},
		{[]string{"check"}, false},
		{nil, false},
	} {
		if got := Requested(tc.args); got != tc.want {
			t.Errorf("Requested(%q) = %v", tc.args, got)
		}
	}
}

func TestLookup(t *testing.T) {
	env := map[string]string{"FLOW_WORK_ITEM_ID": "wi", "HIVE_TOKEN_FILE": "/x", "ADJUTANT_PROVIDER": "google", "ADJUTANT_AUTH_KEEPER": "true"}
	lookup := func(k string) (string, bool) { v, ok := env[k]; return v, ok }
	seen := func(k string) bool { _, ok := Lookup(lookup)(k); return ok }
	if seen("FLOW_WORK_ITEM_ID") || seen("HIVE_TOKEN_FILE") || seen("ADJUTANT_AUTH_KEEPER") || !seen("ADJUTANT_PROVIDER") {
		t.Error("wrong variables without HIVE_URL")
	}
	env["HIVE_URL"] = "http://hive"
	if !seen("HIVE_URL") || !seen("HIVE_TOKEN_FILE") {
		t.Error("Hive variables hidden although HIVE_URL is set")
	}
}
