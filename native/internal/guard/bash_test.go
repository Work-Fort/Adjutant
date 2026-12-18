// SPDX-License-Identifier: Apache-2.0

package guard

import "testing"

func TestCheckBashCommand(t *testing.T) {
	blocked := []struct {
		name string
		cmd  string
	}{
		{
			name: "incident unbounded until curl poll",
			cmd:  `until [ "$(curl -s https://api.github.com/repos/Work-Fort/Sharkfin/pulls/2 | jq -r '.head.sha[0:7]')" = "951d51e" ]; do sleep 10; done`,
		},
		{
			name: "while true loop",
			cmd:  `while true; do gh pr view 1; sleep 5; done`,
		},
		{
			name: "while colon loop",
			cmd:  `while :; do echo hi; done`,
		},
		{
			name: "infinite c-style for loop",
			cmd:  `for ((;;)); do sleep 1; done`,
		},
		{
			name: "long bare sleep seconds",
			cmd:  `sleep 120`,
		},
		{
			name: "long bare sleep minutes",
			cmd:  `sleep 2m`,
		},
		{
			name: "container sharkfin watch",
			cmd:  `sharkfin watch --once --burst 3s`,
		},
		{
			name: "interactive unix watch",
			cmd:  `watch -n 5 ls -la`,
		},
	}

	for _, tc := range blocked {
		t.Run("block/"+tc.name, func(t *testing.T) {
			if err := CheckBashCommand(tc.cmd); err == nil {
				t.Fatalf("expected command to be blocked: %s", tc.cmd)
			}
		})
	}

	allowed := []struct {
		name string
		cmd  string
	}{
		{
			name: "go e2e race suite with 400s timeout",
			cmd:  `SHARKFIN_BINARY=/workspace/build/sharkfin go test -count=1 -race -timeout 400s .`,
		},
		{
			name: "sharkfin watch list management",
			cmd:  `sharkfin watch list && sharkfin watch add general all`,
		},
		{
			name: "bounded while loop counter",
			cmd:  `i=0; while [ "$i" -lt 5 ]; do sleep 2; i=$((i+1)); done`,
		},
		{
			name: "timeout-wrapped retry",
			cmd:  `timeout 60 bash -c 'until curl -sf http://127.0.0.1:8080/health; do sleep 2; done'`,
		},
		{
			name: "heredoc prose mentioning infinite loops",
			cmd:  "sharkfin send sharkfin <<'MSG_EOF'\nAvoid while true and until ... do sleep 10; done in scripts\nMSG_EOF",
		},
		{
			name: "git commit message mentioning while true",
			cmd:  `git commit -m "fix: block while true and sleep 120 loops"`,
		},
		{
			name: "short sleep",
			cmd:  `echo start && sleep 2 && echo done`,
		},
	}

	for _, tc := range allowed {
		t.Run("allow/"+tc.name, func(t *testing.T) {
			if err := CheckBashCommand(tc.cmd); err != nil {
				t.Fatalf("expected command to be allowed, got err=%v for: %s", err, tc.cmd)
			}
		})
	}
}

func TestCheckBackgroundCommand(t *testing.T) {
	for _, cmd := range []string{
		`sleep 600`,
		`until gh run view 1 --exit-status; do sleep 30; done`,
		`bash -c 'while ! curl -sf localhost:8080; do sleep 5; done'`,
		`go test -race ./...`,
		`bash -c 'for i in {1..20}; do make check && break; sleep 60; done'`,
	} {
		if err := CheckBackgroundCommand(cmd); err != nil {
			t.Errorf("blocked %q: %v", cmd, err)
		}
	}
	for _, cmd := range []string{
		`while true; do gh pr view 1; sleep 5; done`,
		`bash -c 'while true; do gh pr view 1; sleep 5; done'`,
		`bash -c "while :; do date; done"`,
		`bash -c 'for ((;;)); do sleep 1; done'`,
		`while sleep 5; do gh pr view 1; done`,
		`until false; do gh pr view 1; sleep 5; done`,
		`sharkfin watch --once`,
		`watch -n 5 ls`,
	} {
		if err := CheckBackgroundCommand(cmd); err == nil {
			t.Errorf("expected %q to be blocked", cmd)
		}
	}
}

// The foreground check leaves the command of `adjutant bg` to the runner, but
// nothing around it.
func TestCheckBashCommandWithBackgroundJob(t *testing.T) {
	for _, cmd := range []string{
		`adjutant bg -- sleep 600`,
		`cd /workspace && adjutant bg --name ci --timeout 20m -- 'until gh run view 1 --exit-status; do sleep 30; done' && echo started`,
		"adjutant bg -- bash -c 'until test -f x\ndo sleep 30\ndone'",
		`id=$(adjutant bg -- sleep 600); echo "$id"`,
		`adjutant cron add --every 1h -- 'Never run while true; do sleep 600; done. Check CI once.'`,
		"adjutant cron add --name ci \\\n  --schedule '0 * * * *' -- \"until it is green, sleep 600\"",
	} {
		if err := CheckBashCommand(cmd); err != nil {
			t.Errorf("blocked %q: %v", cmd, err)
		}
	}
	for _, cmd := range []string{
		`adjutant bg -- make test; sleep 600`,
		`adjutant bg -- make test && until test -f x; do sleep 5; done`,
		"adjutant bg list\nsleep 600",
		"adjutant bg\nsleep 600",
		`adjutant bg -- "$(sleep 600)"`,
		"adjutant bg -- `until test -f x; do sleep 5; done`",
		`adjutant bg -- it's; sleep 600`,
		`sleep 600; adjutant bg list`,
		`adjutant cron add --every 1h -- 'check CI'; sleep 600`,
		`adjutant cron add --every 1h -- "$(sleep 600)"`,
	} {
		if err := CheckBashCommand(cmd); err == nil {
			t.Errorf("expected %q to be blocked", cmd)
		}
	}
}
