// SPDX-License-Identifier: Apache-2.0

package drain

import (
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
)

// tasksSource is a swappable task provider, like a runner replacing its client.
type tasksSource struct {
	mu    sync.Mutex
	tasks []Task
	known bool
}

func (s *tasksSource) set(known bool, tasks ...Task) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.known, s.tasks = known, tasks
}

func (s *tasksSource) get() ([]Task, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Task(nil), s.tasks...), s.known
}

// statusOf serves a Controller on a socket and returns the --status --json object.
func statusOf(t *testing.T, ctl *Controller) map[string]any {
	t.Helper()
	state := t.TempDir()
	c := cli{env: map[string]string{"ADJUTANT_STATE_DIR": state}}
	srv, err := Serve(SocketPath(func(k string) string { return c.env[k] }), ctl, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	code, out, errOut := c.run("--status", "--json")
	if code != 0 {
		t.Fatalf("code=%d err=%q", code, errOut)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("%q: %v", out, err)
	}
	return got
}

func TestStatusJSONBackgroundTasks(t *testing.T) {
	many := make([]Task, 25)
	for i := range many {
		many[i] = Task{Type: "subagent", Name: fmt.Sprintf("t%d", i)}
	}
	for _, tc := range []struct {
		name  string
		known bool
		tasks []Task
		want  int // listed; 0: no list; -1: no count either
		count int
	}{
		{"unknown", false, []Task{{"x", "y"}}, -1, 0},
		{"none", true, nil, 0, 0},
		{"some", true, []Task{{"subagent", "a"}, {"job", "b"}}, 2, 2},
		{"more than 20", true, many, 20, 25},
	} {
		for _, step := range []string{"running", "draining", "drained"} {
			t.Run(tc.name+"/"+step, func(t *testing.T) {
				src := &tasksSource{}
				src.set(tc.known, tc.tasks...)
				ctl := NewController(Options{BackgroundTasks: src.get})
				switch step {
				case "draining":
					ctl.Request()
				case "drained":
					ctl.Request()
					ctl.markDrained(ctl.gen)
				}
				got := statusOf(t, ctl)
				list, has := got["background_tasks"]
				_, hasCount := got["background_task_count"]
				if tc.want < 0 {
					if has || hasCount {
						t.Fatalf("keys present when unknown: %v", got)
					}
					return
				}
				arr, _ := list.([]any)
				if has != (tc.want > 0) || len(arr) != tc.want || !hasCount || int(got["background_task_count"].(float64)) != tc.count {
					t.Fatalf("got %v", got)
				}
				if tc.want > 0 {
					first := arr[0].(map[string]any)
					if first["type"] == "" || first["name"] == "" {
						t.Fatalf("first task %v", first)
					}
				}
			})
		}
	}
}

func TestStatusJSONWithoutProvider(t *testing.T) {
	got := statusOf(t, NewController(Options{}))
	if _, has := got["background_tasks"]; has {
		t.Fatalf("key present without a provider: %v", got)
	}
}

func TestTaskDisappearsWhenItEnds(t *testing.T) {
	src := &tasksSource{}
	src.set(true, Task{"shell", "build"})
	ctl := NewController(Options{BackgroundTasks: src.get})
	if got := statusOf(t, ctl)["background_task_count"]; got != float64(1) {
		t.Fatalf("count %v", got)
	}
	src.set(true)
	got := statusOf(t, ctl)
	if _, has := got["background_tasks"]; has || got["background_task_count"] != float64(0) {
		t.Fatalf("status %v", got)
	}
}

func TestChangeCarriesTaskCountOnly(t *testing.T) {
	src := &tasksSource{}
	var got changes
	ctl := NewController(Options{BackgroundTasks: src.get, OnChange: got.add})

	src.set(false)
	ctl.Request()
	src.set(true, Task{"a", "b"}, Task{"c", "d"})
	ctl.Cancel()
	src.set(true)
	ctl.Request()
	// Starting or ending a task alone is no change.
	n := len(got.got)
	src.set(true, Task{"a", "b"})
	src.set(true)
	got.mu.Lock()
	defer got.mu.Unlock()
	if len(got.got) != n || n != 3 {
		t.Fatalf("%d changes", len(got.got))
	}
	for i, want := range []struct {
		known bool
		n     int
	}{{false, 0}, {true, 2}, {true, 0}} {
		if c := got.got[i]; c.BackgroundTasksKnown != want.known || c.BackgroundTaskCount != want.n {
			t.Errorf("change %d: known=%v count=%d, want %v %d", i, c.BackgroundTasksKnown, c.BackgroundTaskCount, want.known, want.n)
		}
	}
}

func TestStatusWhileSourceIsReplaced(t *testing.T) {
	var cur atomic.Pointer[tasksSource]
	a, b := &tasksSource{}, &tasksSource{}
	a.set(true, Task{"x", "y"})
	cur.Store(a)
	ctl := NewController(Options{BackgroundTasks: func() ([]Task, bool) {
		s := cur.Load()
		if s == nil {
			return nil, false
		}
		return s.get()
	}})
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 300 {
				ctl.BackgroundTasks()
			}
		}()
	}
	for i := range 300 {
		if i%2 == 0 {
			cur.Store(b)
		} else {
			cur.Store(nil)
		}
		b.set(true, Task{"x", "z"})
	}
	wg.Wait()
}
