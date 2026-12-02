package agent

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/Stack-Cairn/K-brain/internal/ai"
	"github.com/Stack-Cairn/K-brain/internal/tools"
)

const planInstruction = "Plan mode is active. Inspect existing files with read, grep, glob and list, read web pages with web_fetch (subject to the user's approval), ask clarifying questions, and use todowrite to develop a concrete implementation plan. Do not execute commands, modify files, operate browsers or desktops, launch tasks, or call external tools. Present the plan for review using ExitPlanMode when available; submission ends the planning turn and implementation requires the user to leave Plan mode."

func (a *Agent) SetPlanMode(enabled bool) { a.planMode.Store(enabled) }
func (a *Agent) PlanMode() bool           { return a.planMode != nil && a.planMode.Load() }

func planToolAllowed(name string) bool {
	switch name {
	case "read", "grep", "glob", "list", "web_fetch", "web_search", "lsp", "question", "todowrite", "Read", "Image", "List", "Glob", "Grep", "AskUserQuestion", "ExitPlanMode", tools.ReadConversationToolName:
		return true
	default:
		return false
	}
}

// ReadOnlyToolAllowed lists the tools a read-only session may use. It is
// stricter than plan mode's list: no todo list and no ExitPlanMode. MCP,
// plugin, host tools, subagent and StartSession are never in it. It matches
// names only, so callers must keep client tools (which may take any free
// name) away from a read-only agent; the backend drops them by source.
func ReadOnlyToolAllowed(name string) bool {
	switch name {
	case "read", "grep", "glob", "list", "web_fetch", "web_search", "lsp", "question", "Read", "Image", "List", "Glob", "Grep", "AskUserQuestion", tools.ReadConversationToolName:
		return true
	default:
		return false
	}
}

// SetReadOnly limits the agent's tools to ReadOnlyToolAllowed until cleared.
func (a *Agent) SetReadOnly(enabled bool) {
	if a.readOnly != nil {
		a.readOnly.Store(enabled)
	}
}

// ReadOnly reports whether SetReadOnly is in effect.
func (a *Agent) ReadOnly() bool { return a.readOnly != nil && a.readOnly.Load() }

// readOnlyTools drops what a read-only agent may not use.
func (a *Agent) readOnlyTools(all []tools.Tool) []tools.Tool {
	if !a.ReadOnly() {
		return all
	}
	out := make([]tools.Tool, 0, len(all))
	for _, tool := range all {
		if ReadOnlyToolAllowed(tool.Def.Function.Name) {
			out = append(out, tool)
		}
	}
	return out
}

func (a *Agent) modeTools(all []tools.Tool) []tools.Tool {
	out := make([]tools.Tool, 0, len(all))
	for _, tool := range all {
		if tool.Def.Function.Name == exitPlanModeName && !a.offersPlanReview() {
			continue
		}
		if planToolAllowed(tool.Def.Function.Name) {
			out = append(out, tool)
			continue
		}
		if a.PlanMode() {
			continue
		}
		run := tool.Run
		tool.Run = func(ctx context.Context, args json.RawMessage) (string, error) {
			if a.PlanMode() {
				return "", errors.New("Plan mode blocks this tool; switch modes before implementation")
			}
			return run(ctx, args)
		}
		out = append(out, tool)
	}
	return out
}

func (a *Agent) modeMessages(messages []ai.Message) []ai.Message {
	if !a.PlanMode() {
		return messages
	}
	out := append([]ai.Message(nil), messages...)
	for i := range out {
		if out[i].Role == "system" {
			out[i].Content += "\n\n" + planInstruction
			return out
		}
	}
	return append([]ai.Message{{Role: "system", Content: planInstruction}}, out...)
}
