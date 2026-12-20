// SPDX-License-Identifier: Apache-2.0

package worker

import (
	"strings"
	"testing"
)

// HandedIn is Template.HandedIn for the default template.
func HandedIn(start, now string) bool { return Template{}.HandedIn(start, now) }

var writer = Template{WorkingStep: "stp_tw_in_progress", HandIn: "trn_tw_hand_in", NoGit: true}

// gitWords are in no text for a worker without a git repository.
var gitWords = []string{"trn_df_review", "combine_branch", "base_branch", "publish_gate", "push", "branch", "ommit", "Combine", "origin", "mise run"}

func requireNoGitWords(t *testing.T, text string) {
	t.Helper()
	for _, bad := range gitWords {
		if strings.Contains(text, bad) {
			t.Errorf("the text has %q:\n%s", bad, text)
		}
	}
}

func TestLoadTemplate(t *testing.T) {
	def := Template{WorkingStep: "stp_df_in_progress", HandIn: "trn_df_review"}
	for _, tc := range []struct {
		name, step, handIn, output string
		want                       Template
		err                        string
	}{
		{name: "nothing set", want: def},
		{name: "blank", step: " ", handIn: "\t", output: " ", want: def},
		{name: "git", output: " git ", want: def},
		{name: "without git", step: " stp_tw_in_progress ", handIn: " trn_tw_hand_in\n", output: " none ", want: writer},
		{name: "only the transition", handIn: "trn-X_1", want: Template{WorkingStep: "stp_df_in_progress", HandIn: "trn-X_1"}},
		{name: "other output", output: "None", err: `FLOW_WORKER_OUTPUT must be git or none, got "None"`},
		{name: "none without a hand-in", step: "stp_x", output: "none", err: "FLOW_WORKER_OUTPUT=none requires FLOW_HAND_IN_TRANSITION"},
		{name: "bad step", step: "stp x", err: "FLOW_WORKING_STEP="},
		{name: "bad transition", handIn: "trn_x;reboot", output: "none", err: "FLOW_HAND_IN_TRANSITION="},
	} {
		env := map[string]string{WorkingStepEnv: tc.step, HandInEnv: tc.handIn, OutputEnv: tc.output}
		got, err := LoadTemplate(func(k string) string { return env[k] })
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s: error %v, want %q", tc.name, err, tc.err)
			}
		} else if err != nil || got != tc.want {
			t.Errorf("%s: %+v, %v, want %+v", tc.name, got, err, tc.want)
		}
	}
}

func TestTemplateHandedIn(t *testing.T) {
	for _, tc := range []struct {
		start, now string
		want       bool
	}{
		{"stp_tw_triage", "stp_tw_in_progress", false},
		{"stp_tw_triage", "stp_tw_review", true},
		{"stp_tw_in_progress", "stp_tw_review", true},
		{"stp_tw_in_progress", "stp_tw_in_progress", false},
	} {
		if got := writer.HandedIn(tc.start, tc.now); got != tc.want {
			t.Errorf("HandedIn(%q, %q) = %v", tc.start, tc.now, got)
		}
	}
}

func TestPromptsWithoutGit(t *testing.T) {
	c := Context{
		Template: writer,
		Item: WorkItem{ID: "wi_1", Title: "Scene 4", Description: "Write the scene.", CurrentStepID: "stp_tw_in_progress",
			Fields: map[string]any{"base_branch": "master", "combine_branch": "feat/x", "scene": "4"}},
		Instance: &Instance{ID: "ins_1", IntegrationConfigs: []Integration{{AdapterType: "combine", Config: map[string]any{"repo": "r"}}}},
	}
	p := FormatPrompt(c)
	requireNoGitWords(t, p)
	for _, want := range []string{"Write the scene.", "- `scene`: `4`", "Do NOT run `sharkfin watch`", "There is no git repository for this item.", "BEFORE the hand-in", "everything left in the VM is lost"} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt lacks %q:\n%s", want, p)
		}
	}
	if want := "`flow items transition wi_1 --transition trn_tw_hand_in`.\n"; !strings.HasSuffix(p, want) {
		t.Errorf("the prompt does not end with %q:\n%s", want, p)
	}
	c.Item.Fields = map[string]any{"combine_branch": "feat/x"}
	if strings.Contains(FormatPrompt(c), "## Fields") {
		t.Error("an empty list of fields")
	}

	r := writer.ContinuePrompt("wi_1", "stp_tw_in_progress", 1, 5, []string{"job"})
	requireNoGitWords(t, r)
	for _, want := range []string{"reminder 1 of 5", "not delivered is lost", "--transition trn_tw_hand_in`", "in the foreground", "Do not wait for an answer", "deliver what you have and report the blocker", "- job\n"} {
		if !strings.Contains(r, want) {
			t.Errorf("reminder lacks %q:\n%s", want, r)
		}
	}
}

// Another transition with git changes only the hand-in command.
func TestPromptsWithConfiguredHandInAndGit(t *testing.T) {
	other := Template{HandIn: "trn_x"}
	c := Context{Item: WorkItem{ID: "wi_1"}}
	want := strings.ReplaceAll(FormatPrompt(c), "trn_df_review", "trn_x")
	if c.Template = other; FormatPrompt(c) != want {
		t.Errorf("prompt:\n%s", FormatPrompt(c))
	}
	want = strings.ReplaceAll(Template{}.ContinuePrompt("wi_1", "s", 1, 5, nil), "trn_df_review", "trn_x")
	if got := other.ContinuePrompt("wi_1", "s", 1, 5, nil); got != want || !strings.Contains(got, "push the branch to Combine `origin`") {
		t.Errorf("reminder:\n%s", got)
	}
}

func TestReworkNoteWithConfiguredHandIn(t *testing.T) {
	start := Transition{TransitionID: "trn_tw_start", FromStepID: "stp_tw_triage", ToStepID: "stp_tw_in_progress"}
	handIn := Transition{TransitionID: "trn_tw_hand_in", FromStepID: "stp_tw_in_progress", ToStepID: "stp_tw_review"}
	hold := Transition{TransitionID: "trn_tw_hold", FromStepID: "stp_tw_review", ToStepID: "stp_tw_hold"}
	back := Transition{TransitionID: "trn_tw_back", FromStepID: "stp_tw_hold", ToStepID: "stp_tw_in_progress", Reason: "too long"}
	long := []Transition{handIn, back}
	for range maxHistoryEntries {
		long = append(long, Transition{TransitionID: "trn_tw_note", FromStepID: "stp_tw_in_progress", ToStepID: "stp_tw_triage"}, start)
	}
	for name, tc := range map[string]struct {
		history []Transition
		want    bool
	}{
		"started":           {[]Transition{start}, false},
		"handed in":         {[]Transition{start, handIn}, false},
		"not back yet":      {[]Transition{start, handIn, hold}, false},
		"sent back":         {[]Transition{start, handIn, hold, back}, true},
		"longer than shown": {long, true},
		"other rework":      {[]Transition{{TransitionID: "trn_df_rework", ToStepID: "stp_tw_in_progress"}}, false},
	} {
		p := FormatPrompt(Context{Template: writer, Item: WorkItem{ID: "wi_1"}, History: tc.history})
		if got := strings.Contains(p, "sent back for rework"); got != tc.want {
			t.Errorf("%s: rework note %v, want %v", name, got, tc.want)
		}
	}
}

func TestReworkNoteDefaultTemplate(t *testing.T) {
	tr := func(id, from, to string) Transition {
		return Transition{TransitionID: id, FromStepID: from, ToStepID: to}
	}
	start := tr("trn_df_start", "stp_df_triage", "stp_df_in_progress")
	review := tr("trn_df_review", "stp_df_in_progress", "stp_df_local_review")
	publish := tr("trn_df_approve", "stp_df_local_review", "stp_df_publish_gate")
	requeue := tr("trn_df_requeue", "stp_df_in_progress", "stp_df_triage")
	rework := tr("trn_df_rework", "stp_df_local_review", "stp_df_in_progress")
	prOpen := tr("trn_df_publish", "stp_df_publish_gate", "stp_df_github_pr_open")
	prRework := tr("trn_df_pr_rework", "stp_df_github_pr_open", "stp_df_in_progress")
	reviewRework := tr("trn_df_review_rework", "stp_df_local_review", "stp_df_in_progress")
	filler := []Transition{}
	for range maxHistoryEntries {
		filler = append(filler, tr("trn_df_note", "stp_df_in_progress", "stp_df_triage"), start)
	}
	for name, tc := range map[string]struct {
		history []Transition
		want    bool
	}{
		"started":                  {[]Transition{start}, false},
		"handed in":                {[]Transition{start, review}, false},
		"at publish gate":          {[]Transition{start, review, publish}, false},
		"requeued, never handed":   {[]Transition{start, requeue, start}, false},
		"rework":                   {[]Transition{start, review, rework}, true},
		"pr rework":                {[]Transition{start, review, publish, prOpen, prRework}, true},
		"review rework":            {[]Transition{start, review, reviewRework}, true},
		"hand-in older than shown": {append([]Transition{start, review, rework}, filler...), true},
	} {
		p := FormatPrompt(Context{Item: WorkItem{ID: "wi_1"}, History: tc.history})
		if got := strings.Contains(p, "sent back for rework"); got != tc.want {
			t.Errorf("%s: rework note %v, want %v", name, got, tc.want)
		}
	}
}
