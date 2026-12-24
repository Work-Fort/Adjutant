// SPDX-License-Identifier: Apache-2.0

package drain

import (
	"math"
	"testing"
	"time"

	"github.com/Work-Fort/Proto/wire"
)

// TestStatusMessage pins the JSON that Hive reads: profile_revision, ready and
// healthy are always there, empty lists, strings and unset times never.
func TestStatusMessage(t *testing.T) {
	at := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		resp response
		want string
	}{
		{"nothing set", response{State: Running, AuthRefs: []string{}, SecretRefs: []string{}},
			`{"state":"running","profile_revision":0,"ready":false,"healthy":false}`},
		{"everything", response{
			State: Draining, Since: at, ProfileRevision: 7, Ready: true, BootError: "no folder",
			Health:   Health{Reason: ReasonSignIn, Since: at.Add(time.Second), Detail: "login expired"},
			AuthRefs: []string{"claude"}, SecretRefs: []string{"key"},
			TasksKnown: true, BackgroundTasks: []Task{{"shell", "go test"}}, BackgroundTaskCount: 21,
		}, `{"state":"draining","since":"2026-12-23T10:00:00Z","profile_revision":7,"ready":true,"error":"no folder",` +
			`"healthy":false,"unhealthy_reason":"sign_in","unhealthy_since":"2026-12-23T10:00:01Z","unhealthy_detail":"login expired",` +
			`"auth_refs":["claude"],"secret_refs":["key"],"background_tasks":[{"type":"shell","name":"go test"}],"background_task_count":21}`},
		{"no tasks", response{State: Drained, Ready: true, Health: Health{Healthy: true}, TasksKnown: true},
			`{"state":"drained","profile_revision":0,"ready":true,"healthy":true,"background_task_count":0}`},
		{"revision out of range", response{State: Running, ProfileRevision: math.MaxInt64},
			`{"state":"running","profile_revision":4294967295,"ready":false,"healthy":false}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := wire.Marshal(statusMessage(tc.resp))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want {
				t.Errorf("got  %s\nwant %s", got, tc.want)
			}
		})
	}
}
