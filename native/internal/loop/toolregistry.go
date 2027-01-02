// SPDX-License-Identifier: Apache-2.0

package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/Work-Fort/Adjutant/native/internal/llm"
)

// ToolHandler runs one call of a tool with the raw JSON arguments from the
// model. The Content and Images of the message it returns are the result;
// the runner sets Role and ToolCallID.
type ToolHandler func(ctx context.Context, arguments string) llm.Message

// ToolRegistry holds the tools of a session. It is the only source of both the
// tools advertised to the model and those dispatched, so a tool that is not
// registered cannot run. Create one with NewToolRegistry.
type ToolRegistry struct {
	tools    []llm.Tool // in registration order
	handlers map[string]boundHandler
}

// boundHandler gets the Runner it runs for, so that a registry holds no state
// of a session.
type boundHandler func(r *Runner, ctx context.Context, arguments string) llm.Message

// NewToolRegistry returns a registry with the control tools every session
// needs: save_handoff and record_summary (used by compaction).
func NewToolRegistry() *ToolRegistry {
	g := &ToolRegistry{handlers: map[string]boundHandler{}}
	g.add(saveHandoffTool(), (*Runner).saveHandoff)
	g.add(recordSummaryTool(), (*Runner).recordSummary)
	return g
}

// localTools is the registry of a standalone runner. The order is part of the
// prompt prefix that providers cache.
func localTools() *ToolRegistry {
	g := &ToolRegistry{handlers: map[string]boundHandler{}}
	g.add(bashTool(), (*Runner).bash)
	g.add(viewImageTool(), (*Runner).viewImage)
	g.add(saveHandoffTool(), (*Runner).saveHandoff)
	g.add(recordSummaryTool(), (*Runner).recordSummary)
	return g
}

// Register adds a tool. It fails for a tool without a name or handler, and for
// a name that is already registered. tool.Function.Parameters must not be
// changed afterwards.
func (g *ToolRegistry) Register(tool llm.Tool, handler ToolHandler) error {
	name := tool.Function.Name
	if name == "" {
		return errors.New("register tool: the name is empty")
	}
	if handler == nil {
		return fmt.Errorf("register tool %q: no handler", name)
	}
	if _, ok := g.handlers[name]; ok {
		return fmt.Errorf("register tool %q: already registered", name)
	}
	if tool.Type == "" {
		tool.Type = "function"
	}
	g.add(tool, func(_ *Runner, ctx context.Context, arguments string) llm.Message {
		return handler(ctx, arguments)
	})
	return nil
}

func (g *ToolRegistry) add(tool llm.Tool, run boundHandler) {
	if g.handlers == nil {
		g.handlers = map[string]boundHandler{}
	}
	g.tools = append(g.tools, tool)
	g.handlers[tool.Function.Name] = run
}

func (g *ToolRegistry) clone() *ToolRegistry {
	return &ToolRegistry{tools: slices.Clone(g.tools), handlers: maps.Clone(g.handlers)}
}

// setTools replaces the tools of the runner with a copy of g, unless g is nil.
func (r *Runner) setTools(g *ToolRegistry) {
	if g == nil {
		return
	}
	// The measured prompt size counts the advertised tools.
	if !reflect.DeepEqual(r.registry.tools, g.tools) {
		r.resetPromptUsage()
	}
	r.registry = g.clone()
}

func (r *Runner) bash(ctx context.Context, arguments string) llm.Message {
	return llm.Message{Content: r.runBash(ctx, arguments)}
}

func (r *Runner) viewImage(ctx context.Context, arguments string) llm.Message {
	var args struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal([]byte(arguments), &args); err != nil {
		return llm.Message{Content: fmt.Sprintf("error: invalid view_image arguments: %v", err)}
	}
	read := r.readFile
	if read == nil {
		read = localFile(r.cfg.Workspace)
	}
	return viewImage(ctx, read, args.Path)
}

func (r *Runner) recordSummary(context.Context, string) llm.Message {
	return llm.Message{Content: "summary recorded"}
}

func (r *Runner) saveHandoff(ctx context.Context, arguments string) llm.Message {
	if r.handoffSave == nil {
		return llm.Message{Content: "error: save_handoff works only when you are asked for a handoff note before a restart"}
	}
	var args struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal([]byte(arguments), &args); err != nil {
		return llm.Message{Content: fmt.Sprintf("error: invalid save_handoff arguments: %v", err)}
	}
	if strings.TrimSpace(args.Content) == "" {
		return llm.Message{Content: "error: content must not be empty"}
	}
	return llm.Message{Content: r.handoffSave(ctx, args.Content)}
}

func bashTool() llm.Tool {
	return llm.Tool{
		Type: "function",
		Function: llm.ToolFunction{
			Name:        "bash",
			Description: "Execute a bash command inside the workspace. Use installed CLI tools such as sharkfin, git, mise, jq, and curl.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command": map[string]any{
						"type":        "string",
						"description": "Shell command to execute via bash -lc",
					},
				},
				"required": []string{"command"},
			},
		},
	}
}

func viewImageTool() llm.Tool {
	return llm.Tool{
		Type: "function",
		Function: llm.ToolFunction{
			Name:        "view_image",
			Description: "Open a local PNG, JPEG, WebP or GIF file, such as a screenshot, and see it as an image.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{
						"type":        "string",
						"description": "Path of the image file, absolute or relative to the workspace",
					},
				},
				"required": []string{"path"},
			},
		},
	}
}

func saveHandoffTool() llm.Tool {
	return llm.Tool{
		Type: "function",
		Function: llm.ToolFunction{
			Name:        "save_handoff",
			Description: "Save your handoff note for your next session before a restart (Markdown, at most 32 KiB). It works only when you are asked for a handoff note; it replaces any earlier note.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"content": map[string]any{
						"type":        "string",
						"description": "The complete handoff note",
					},
				},
				"required": []string{"content"},
			},
		},
	}
}

func recordSummaryTool() llm.Tool {
	return llm.Tool{
		Type: "function",
		Function: llm.ToolFunction{
			Name:        "record_summary",
			Description: "Record a concise handoff summary when asked to compact conversation history.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"summary": map[string]any{
						"type":        "string",
						"description": "Concise handoff summary preserving active task, decisions, edited files, and next steps",
					},
				},
				"required": []string{"summary"},
			},
		},
	}
}
