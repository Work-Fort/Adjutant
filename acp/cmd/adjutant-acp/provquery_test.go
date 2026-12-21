package main

import (
	"testing"

	"github.com/Work-Fort/Adjutant/acp/internal/config"
	"github.com/Work-Fort/Adjutant/acp/internal/hive"
)

func TestRunningQueryWindow(t *testing.T) {
	cfg := config.Config{ClaudeContextWindow: 0}
	if q := runningQuery(cfg, " m "); q.Model != "m" || q.ContextWindow != 0 {
		t.Fatalf("no window: %+v", q)
	}
	cfg.ClaudeContextWindow = -3
	if q := runningQuery(cfg, "m"); q.ContextWindow != 0 {
		t.Fatalf("negative window sent: %+v", q)
	}
}

func TestNeedsRefetch(t *testing.T) {
	prov := func(echo, agent string, window int) hive.ProvisioningResponse {
		p := hive.ProvisioningResponse{Model: echo, ContextWindow: window}
		p.Agent.Model = agent
		return p
	}
	for name, tc := range map[string]struct {
		prov          hive.ProvisioningResponse
		sent, running hive.ProvisioningQuery
		want          bool
	}{
		"same echoed model":         {prov("m", "", 0), hive.ProvisioningQuery{}, hive.ProvisioningQuery{Model: "m"}, false},
		"dispatch model differs":    {prov("profile-m", "", 0), hive.ProvisioningQuery{}, hive.ProvisioningQuery{Model: "dispatch-m"}, true},
		"older hive, sent same":     {prov("", "", 0), hive.ProvisioningQuery{Model: "m"}, hive.ProvisioningQuery{Model: "m"}, false},
		"older hive, agent differs": {prov("", "a", 0), hive.ProvisioningQuery{}, hive.ProvisioningQuery{Model: "b"}, true},
		"model unknown":             {prov("m", "", 0), hive.ProvisioningQuery{}, hive.ProvisioningQuery{}, false},
		"window differs":            {prov("m", "", 100), hive.ProvisioningQuery{}, hive.ProvisioningQuery{Model: "m", ContextWindow: 200}, true},
		"window same":               {prov("m", "", 200), hive.ProvisioningQuery{}, hive.ProvisioningQuery{Model: "m", ContextWindow: 200}, false},
		"older hive no window echo": {prov("m", "", 0), hive.ProvisioningQuery{}, hive.ProvisioningQuery{Model: "m", ContextWindow: 200}, false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := needsRefetch(tc.prov, tc.sent, tc.running); got != tc.want {
				t.Fatalf("got %v", got)
			}
		})
	}
}
