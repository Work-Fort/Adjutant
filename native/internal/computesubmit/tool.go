// SPDX-License-Identifier: Apache-2.0

package computesubmit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Work-Fort/Adjutant/native/internal/llm"
	"github.com/Work-Fort/Adjutant/native/internal/loop"
)

// RegisterTool adds run_compute, which submits through submitter, to registry.
func RegisterTool(registry *loop.ToolRegistry, submitter Submitter) error {
	if submitter == nil {
		return errors.New("register run_compute: no submitter")
	}
	property := func(kind, description string) map[string]any {
		return map[string]any{"type": kind, "description": description}
	}
	command := property("array", "Instead of profile: an allowed tool and its arguments")
	command["items"] = map[string]any{"type": "string"}
	inputs := property("object", "Parameters of the profile")
	inputs["additionalProperties"] = map[string]any{"type": "string"}
	return registry.Register(llm.Tool{Type: "function", Function: llm.ToolFunction{
		Name:        "run_compute",
		Description: "Submit a job to run on separate compute: either a prepared profile on a repository, or an allowed tool. It returns as soon as the job is accepted, not when it is done.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"profile": property("string", "Name of a prepared job profile"),
				"target": map[string]any{
					"type":        "object",
					"description": "What the profile runs on",
					"properties": map[string]any{
						"repo": property("string", "Repository name"),
						"ref":  property("string", "Full commit ID, or a ref that the profile allows"),
					},
					"required": []string{"repo"},
				},
				"inputs":          inputs,
				"command":         command,
				"idempotency_key": property("string", "Leave out for a new job. To repeat a submission whose outcome is unknown, give its key."),
			},
		},
	}}, func(ctx context.Context, arguments string) llm.Message {
		return llm.Message{Content: runCompute(ctx, submitter, arguments)}
	})
}

func runCompute(ctx context.Context, submitter Submitter, arguments string) string {
	var args struct {
		IdempotencyKey string `json:"idempotency_key"`
		Profile        string `json:"profile"`
		Target         struct {
			Repo string `json:"repo"`
			Ref  string `json:"ref"`
		} `json:"target"`
		Inputs  map[string]string `json:"inputs"`
		Command []string          `json:"command"`
	}
	d := json.NewDecoder(strings.NewReader(arguments))
	// Running a job without something that was asked for is worse than not
	// running it.
	d.DisallowUnknownFields()
	if err := d.Decode(&args); err != nil {
		return fmt.Sprintf("error: invalid run_compute arguments: %v", err)
	}
	if args.IdempotencyKey == "" {
		args.IdempotencyKey = NewIdempotencyKey()
	}
	receipt, err := submitter.Submit(ctx, Request{
		IdempotencyKey: args.IdempotencyKey,
		Profile:        args.Profile,
		Target:         Target(args.Target),
		Inputs:         args.Inputs,
		Command:        args.Command,
	})
	var refused *RefusedError
	var uncertain *UncertainError
	switch {
	case errors.As(err, &uncertain):
		return fmt.Sprintf("error: %v\nstatus: unknown\nidempotency_key: %s\nThe job may be running. Don't submit it again without this idempotency_key: that could run it twice.", err, uncertain.IdempotencyKey)
	case errors.As(err, &refused):
		return fmt.Sprintf("error: %v\nstatus: refused\nidempotency_key: %s", err, refused.IdempotencyKey)
	case err != nil:
		return fmt.Sprintf("error: nothing was submitted: %v", err)
	}
	out := fmt.Sprintf("status: %s\nsubmission_id: %s\n", receipt.Status, receipt.SubmissionID)
	if receipt.AttemptID != "" {
		out += fmt.Sprintf("attempt_id: %s\n", receipt.AttemptID)
	}
	return out + "idempotency_key: " + receipt.IdempotencyKey
}
