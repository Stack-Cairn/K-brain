package agent

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Stack-Cairn/K-brain/internal/ai"
	"github.com/Stack-Cairn/K-brain/internal/tools"
)

// ReadConversation only reads persisted history the user referenced, so Plan
// mode keeps it offered and runnable.
func TestPlanModeKeepsReadConversation(t *testing.T) {
	if !planToolAllowed(tools.ReadConversationToolName) {
		t.Fatal("plan mode should keep ReadConversation")
	}
	a := New(nil, "model", 100, "system")
	a.SetPlanMode(true)
	tool := tools.Tool{Def: ai.NewTool(tools.ReadConversationToolName, "read", `{"type":"object"}`), Run: func(context.Context, json.RawMessage) (string, error) {
		return "ok", nil
	}}
	got := a.modeTools([]tools.Tool{tool})
	if len(got) != 1 {
		t.Fatalf("plan mode tools = %d", len(got))
	}
	if out, err := got[0].Run(context.Background(), json.RawMessage(`{}`)); err != nil || out != "ok" {
		t.Fatalf("run = %q, %v", out, err)
	}
}
