// SPDX-License-Identifier: Apache-2.0

package config

import (
	"os"
	"testing"
	"time"
)

func TestLoadKeeperDefaults(t *testing.T) {
	env := map[string]string{"ADJUTANT_STATE_DIR": "/data"}
	k, err := LoadKeeper(func(key string) string { return env[key] })
	if err != nil {
		t.Fatal(err)
	}
	want := KeeperSettings{
		StateDir: "/data/chatgpt-keeper", Interval: 5 * time.Second, ProbeInterval: 5 * time.Minute, RefreshLead: 5 * time.Minute,
		RefreshTimeout: 30 * time.Second, RequestTTL: 24 * time.Hour, OutputMode: 0o600,
	}
	if k != want {
		t.Errorf("got %+v, want %+v", k, want)
	}
}

func TestLoadKeeperSettings(t *testing.T) {
	env := map[string]string{
		"ADJUTANT_AUTH_KEEPER":                 "1",
		"ADJUTANT_AUTH_KEEPER_ACCOUNT":         " chatgpt-main ",
		"ADJUTANT_AUTH_KEEPER_CHATGPT_OUT":     "/run/workfort-auth/chatgpt/access-token",
		"ADJUTANT_AUTH_KEEPER_STATE_DIR":       "/keeper",
		"ADJUTANT_AUTH_KEEPER_INTERVAL":        "10s",
		"ADJUTANT_AUTH_KEEPER_PROBE_INTERVAL":  "0",
		"ADJUTANT_AUTH_KEEPER_REFRESH_LEAD":    "10m",
		"ADJUTANT_AUTH_KEEPER_REFRESH_TIMEOUT": "1m",
		"ADJUTANT_AUTH_KEEPER_REQUEST_TTL":     "48h",
		"ADJUTANT_AUTH_KEEPER_OUTPUT_MODE":     "0644",
	}
	k, err := LoadKeeper(func(key string) string { return env[key] })
	if err != nil {
		t.Fatal(err)
	}
	want := KeeperSettings{
		Enabled: true, Account: "chatgpt-main", OutputPath: "/run/workfort-auth/chatgpt/access-token", StateDir: "/keeper",
		Interval: 10 * time.Second, RefreshLead: 10 * time.Minute, RefreshTimeout: time.Minute, RequestTTL: 48 * time.Hour,
		OutputMode: os.FileMode(0o644),
	}
	if k != want {
		t.Errorf("got %+v, want %+v", k, want)
	}
}

func TestLoadKeeperRefusesBadValues(t *testing.T) {
	for key, value := range map[string]string{
		"ADJUTANT_AUTH_KEEPER":                "maybe",
		"ADJUTANT_AUTH_KEEPER_INTERVAL":       "often",
		"ADJUTANT_AUTH_KEEPER_PROBE_INTERVAL": "-1s",
		"ADJUTANT_AUTH_KEEPER_REFRESH_LEAD":   "-1m",
		"ADJUTANT_AUTH_KEEPER_REQUEST_TTL":    "49h",
		"ADJUTANT_AUTH_KEEPER_OUTPUT_MODE":    "rw",
	} {
		if _, err := LoadKeeper(func(k string) string {
			if k == key {
				return value
			}
			return ""
		}); err == nil {
			t.Errorf("%s=%s accepted", key, value)
		}
	}
}

func TestKeeperMode(t *testing.T) {
	for _, tc := range []struct {
		share, account, out string
		ok                  bool
	}{
		{share: "/share", ok: true},
		{account: "a", out: "/out", ok: true},
		{account: "a", ok: true}, // refused by the keeper, as before
		{},
		{share: "/share", account: "a"},
		{share: "/share", out: "/out"},
		{share: "/share", account: "a", out: "/out"},
	} {
		env := map[string]string{
			"ADJUTANT_AUTH_KEEPER_SHARE_DIR": " " + tc.share, "ADJUTANT_AUTH_KEEPER_ACCOUNT": tc.account,
			"ADJUTANT_AUTH_KEEPER_CHATGPT_OUT": tc.out,
		}
		k, err := LoadKeeper(func(key string) string { return env[key] })
		if err != nil || k.ShareDir != tc.share {
			t.Fatalf("%+v: %+v, %v", tc, k, err)
		}
		if err := k.CheckMode(); (err == nil) != tc.ok {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}
