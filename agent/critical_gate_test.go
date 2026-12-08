package agent

import (
	"context"
	"encoding/json"
	"testing"

	actool "github.com/Autumn-27/norma/tool"
)

// Every agent tool passes through CriticalGate before its handler runs.
func TestCriticalGateWrapsEveryAgentTool(t *testing.T) {
	ran := 0
	base := []actool.CoreTool{actool.Build(actool.Spec{
		Name:   "Bash",
		Schema: map[string]any{"type": "object"},
		Run: func(context.Context, json.RawMessage, *actool.ToolContext) (actool.Result, error) {
			ran++
			return actool.Result{}, nil
		},
	})}
	var seen []bool
	prev := CriticalGate
	t.Cleanup(func() { CriticalGate = prev })
	CriticalGate = func(_ context.Context, agentKey, tool string, _ json.RawMessage, inBase bool) (bool, string) {
		seen = append(seen, inBase)
		return false, "needs approval"
	}
	tools, _, cleanup := AugmentTools(context.Background(), "planner", base)
	defer cleanup()
	var bash actool.CoreTool
	for _, tl := range tools {
		if tl.Name() == "Bash" {
			bash = tl
		}
	}
	if bash == nil {
		t.Fatal("Bash missing")
	}
	res, err := bash.Call(context.Background(), json.RawMessage(`{"command":"sqlmap -u x"}`), nil)
	if err != nil || !res.IsError {
		t.Fatalf("blocked call result = %+v, %v", res, err)
	}
	if ran != 0 {
		t.Fatal("handler ran despite gate block")
	}
	if len(seen) != 1 || !seen[0] {
		t.Fatalf("gate calls = %v", seen)
	}
	CriticalGate = func(context.Context, string, string, json.RawMessage, bool) (bool, string) { return true, "" }
	if _, err := bash.Call(context.Background(), json.RawMessage(`{"command":"ls"}`), nil); err != nil || ran != 1 {
		t.Fatalf("allowed call: ran=%d err=%v", ran, err)
	}
}
