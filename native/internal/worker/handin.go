// SPDX-License-Identifier: Apache-2.0

package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// CurrentStep reads the item's current step. It retries every kind of failure,
// within opts.Attempts, because giving up ends the worker.
func CurrentStep(ctx context.Context, opts Options) (string, error) {
	bin := opts.FlowBin
	if bin == "" {
		bin = "flow"
	}
	attempts := max(opts.Attempts, 1)
	for i := 1; ; i++ {
		step, err := readStep(ctx, bin, opts.WorkItemID)
		if err == nil {
			return step, nil
		}
		err = fmt.Errorf("flow items get %s: %w", opts.WorkItemID, err)
		if ctx.Err() != nil || i == attempts {
			return "", err
		}
		if opts.Logf != nil {
			opts.Logf("reading the current step failed (attempt %d/%d, retrying): %v", i, attempts, err)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(opts.Interval):
		}
	}
}

func readStep(ctx context.Context, bin, itemID string) (string, error) {
	if strings.TrimSpace(itemID) == "" {
		return "", errors.New("work item id is required")
	}
	raw, err := runFlow(ctx, bin, "items", "get", itemID, "--json")
	if err != nil {
		return "", err
	}
	var item struct {
		ID            string `json:"id"`
		CurrentStepID string `json:"current_step_id"`
	}
	if err := json.Unmarshal(raw, &item); err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidResponse, err)
	}
	if item.ID != itemID || item.CurrentStepID == "" {
		return "", fmt.Errorf("%w: item %q at step %q", ErrInvalidResponse, item.ID, item.CurrentStepID)
	}
	return item.CurrentStepID, nil
}

// ContinuePrompt tells the agent that it ended its turn without handing the
// item in. running names background commands that have not ended.
func (t Template) ContinuePrompt(itemID, step string, reminder, reminders int, running []string) string {
	t = t.withDefaults()
	var b strings.Builder
	fmt.Fprintf(&b, "[Notice from the runner, reminder %d of %d] Your turn ended, but work item `%s` is still in progress (step `%s`): it has not been handed in. ", reminder, reminders, itemID, step)
	if t.NoGit {
		b.WriteString("Ending your turn shuts this worker down, and everything that is not delivered is lost.\n\n")
	} else {
		b.WriteString("Ending your turn shuts this worker down, and everything that is not pushed is lost.\n\n")
	}
	b.WriteString("Continue now in this session:\n")
	if t.NoGit {
		b.WriteString("- Finish the work and deliver the result the way the item's description and your role instructions say. There is no git repository for this item.\n")
	} else {
		b.WriteString("- Finish the work, commit it and push the branch to Combine `origin`.\n")
		fmt.Fprintf(&b, "- Make sure the item's `combine_branch` names that branch: `flow items update %s --fields-patch '{\"combine_branch\":\"<branch>\"}'`.\n", itemID)
	}
	b.WriteString(reportInstruction)
	fmt.Fprintf(&b, "- Then hand the item in: `flow items transition %s --transition %s`.\n", itemID, t.HandIn)
	b.WriteString("- Run commands in the foreground and wait for them; do not end your turn while one is still running.\n")
	b.WriteString("- Do not wait for an answer: a reply reaches you only after your turn ends, if at all. Use your best judgement, and note open questions with `--reason` when you hand the item in.\n")
	save := "push"
	if t.NoGit {
		save = "deliver"
	}
	fmt.Fprintf(&b, "- Only if you cannot finish without an answer: %s what you have and report the blocker in the project's Sharkfin channel (once). Do not hand the item in.\n", save)
	if len(running) > 0 {
		b.WriteString("\nThese background commands are still running. Wait for their result, or stop them if you do not need them:\n")
		for _, r := range running {
			fmt.Fprintf(&b, "- %s\n", r)
		}
	}
	return b.String()
}

const reportInstruction = "- If a report is requested or you are unsure about anything, write your report or concerns BEFORE the hand-in command, as text of its own. Nothing written after the hand-in is kept.\n"
