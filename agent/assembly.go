package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/cskwork/scopeweaver/locale"
	"log"
	"runtime/debug"

	actool "github.com/Autumn-27/norma/tool"
)

// DeferredInfo carries the deferred-tools wiring an agent needs to build its
// Options: the MCP tool names whose schemas are withheld, the subset listed in the
// global system-prompt block (non-skill-gated), and the shared session unlock set.
// UnlockSkill unlocks a named skill's MCPs — hosts call it to rebuild the unlock set
// from history on a resumed session (design doc C2).
type DeferredInfo struct {
	FindingGuidance string            // derived from the final permitted tools, including DB overrides
	Deferred        []string          // all MCP tool names (schema withheld)
	GlobalNames     []string          // MCP names to list in the system-prompt block
	Unlock          *actool.UnlockSet // shared call-gate; nil when no MCP tools
	UnlockSkill     func(skillName string)
}

// ToolAugment, if set, returns the EXTRA tools an agent should see beyond its
// built-in base set — the agent's visible skills (packed into one Skill meta-tool)
// and visible MCP servers (expanded to mcp__server__tool). It also returns the
// DeferredInfo describing how those MCP tools are deferred/gated. The server wires
// it to the PG agent_visibility table. cleanup releases any spawned MCP clients.
//
// When nil, agents run with only their built-in tools — behavior is unchanged
// until a user assigns a skill/MCP to the agent in the UI.
var ToolAugment func(ctx context.Context, agentKey string) (extra []actool.CoreTool, def DeferredInfo, cleanup func())

// CriticalGate, if set, is the human approval gate for critical actions. It runs
// inside every agent tool call, immediately before the handler, so it holds for
// all agents (planner, worker, main agent, chat) whether or not the run has guard
// hooks. inBase reports whether the tool is part of the agent's code-built-in
// base set. It returns ok=false and a model-facing message to block the call.
// The server wires it to the Interceptor.
var CriticalGate func(ctx context.Context, agentKey, tool string, input json.RawMessage, inBase bool) (ok bool, msg string)

// AugmentTools returns base plus the agent's visible skill/MCP tools, the
// DeferredInfo, and a cleanup func the caller must defer (closes MCP clients).
// Built-in base tools remain in code and are not filtered for visibility.
func AugmentTools(ctx context.Context, agentKey string, base []actool.CoreTool) ([]actool.CoreTool, DeferredInfo, func()) {
	var (
		def     DeferredInfo
		cleanup = func() {}
		out     = base
	)
	if ToolAugment != nil {
		var extra []actool.CoreTool
		var cl func()
		extra, def, cl = ToolAugment(ctx, agentKey)
		if cl != nil {
			cleanup = cl
		}
		if len(extra) > 0 {
			out = append(append([]actool.CoreTool{}, base...), extra...)
		}
	}
	// DB tools table has the final say on the built-in tools: drop the ones this
	// agent isn't bound to (or that are disabled) and swap in overridden
	// descriptions/schemas + default injection. MCP/skill/host tools have no row
	// and pass through untouched, so deferred/unlock wiring stays consistent.
	if ToolResolve != nil {
		out = ToolResolve(ctx, agentKey, out)
	}
	out = localizeBuiltinTools(out, locale.FromContext(ctx))
	out, def.FindingGuidance = findingWorkflowTools(agentKey, out, locale.FromContext(ctx))
	inBase := make(map[string]bool, len(base))
	for _, t := range base {
		inBase[t.Name()] = true
	}
	for i, t := range out {
		out[i] = &guardedTool{CoreTool: t, agentKey: agentKey, inBase: inBase[t.Name()]}
	}
	return out, def, cleanup
}

// guardPanic turns a panicking tool handler into an ordinary tool error. The
// harness runs each tool on its own goroutine, so a panic inside a handler can't
// be recovered by the caller that started the run — it takes the whole process
// down, and on restart the agent replays the same call and crashes again. Applied
// last, so it covers every tool the agent can reach: domain, SDK, MCP and skill.
func guardPanic(t actool.CoreTool) actool.CoreTool { return &guardedTool{CoreTool: t} }

type guardedTool struct {
	actool.CoreTool
	agentKey string
	inBase   bool
}

func (g *guardedTool) Call(ctx context.Context, in json.RawMessage, tc *actool.ToolContext) (res actool.Result, err error) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[tools] %s panic: %v\n%s", g.Name(), r, debug.Stack())
			res, err = actool.Errorf(fmt.Sprintf(locale.Text(locale.FromContext(ctx), "Tool %s internal error: %v (this call failed; try different arguments or another tool)"), g.Name(), r)), nil
		}
	}()
	if gate := CriticalGate; gate != nil {
		if ok, msg := gate(ctx, g.agentKey, g.Name(), in, g.inBase); !ok {
			return actool.Errorf("[ScopeWeaver platform control, not target defense] This call was blocked by the platform. Reason: " + msg), nil
		}
	}
	return g.CoreTool.Call(ctx, in, tc)
}
