package intercept

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/cskwork/scopeweaver/db"
	"github.com/cskwork/scopeweaver/locale"
)

// settingApprovedTools holds extra tool names (JSON array) an operator has added to
// the pre-approved toolset, e.g. a trusted MCP browser tool. Built-in tools are
// always pre-approved and need no entry.
const settingApprovedTools = "approval_gate_approved_tools"

// ErrReviewerRequired is returned when a critical approval is decided without a
// reviewer name.
var ErrReviewerRequired = errors.New("a reviewer name is required to decide a critical action")

// GetApprovedTools returns the operator-maintained extra pre-approved tool names.
func (i *Interceptor) GetApprovedTools() []string {
	val, ok, err := i.db.GetSetting(settingApprovedTools)
	if err != nil || !ok {
		return []string{}
	}
	var names []string
	if json.Unmarshal([]byte(val), &names) != nil {
		return []string{}
	}
	return names
}

// SetApprovedTools persists the extra pre-approved tool names.
func (i *Interceptor) SetApprovedTools(names []string) error {
	clean := make([]string, 0, len(names))
	seen := map[string]bool{}
	for _, n := range names {
		n = strings.TrimSpace(n)
		if n != "" && !seen[n] {
			seen[n] = true
			clean = append(clean, n)
		}
	}
	b, _ := json.Marshal(clean)
	return i.db.SetSetting(settingApprovedTools, string(b))
}

func (i *Interceptor) isOperatorApproved(tool string) bool {
	for _, n := range i.GetApprovedTools() {
		if n == tool {
			return true
		}
	}
	return false
}

// approvalTokens carries a just-granted approval from the guard hook to the tool
// layer for the same call, so one approval covers one execution and the reviewer
// is never asked twice. Tokens are single-use and expire.
var approvalTokens = struct {
	sync.Mutex
	m map[string]time.Time
}{m: map[string]time.Time{}}

const approvalTokenTTL = 10 * time.Minute

func tokenKey(tool string, input []byte) string { return tool + ":" + digestInput(input) }

func grantToken(tool string, input []byte) {
	approvalTokens.Lock()
	defer approvalTokens.Unlock()
	now := time.Now()
	for k, t := range approvalTokens.m {
		if now.Sub(t) > approvalTokenTTL {
			delete(approvalTokens.m, k)
		}
	}
	approvalTokens.m[tokenKey(tool, input)] = now
}

func consumeToken(tool string, input []byte) bool {
	approvalTokens.Lock()
	defer approvalTokens.Unlock()
	k := tokenKey(tool, input)
	t, ok := approvalTokens.m[k]
	if !ok {
		return false
	}
	delete(approvalTokens.m, k)
	return time.Since(t) <= approvalTokenTTL
}

// IsCritical classifies a call for the guard hook so ordinary rules and the LLM
// judge do not pre-empt (or duplicate) the critical gate.
func (i *Interceptor) IsCritical(tool string, input []byte) bool {
	_, ok := ClassifyCritical(tool, input, false)
	return ok
}

// GateCritical is the critical-action approval gate. It is called from the agent
// tool layer immediately before a tool executes. It returns (true, "") when the
// call may run: either it is routine, or a reviewer approved this exact call.
// Otherwise it returns false and a message for the model.
//
// taskID/agentName are fallbacks for runs whose context carries no task metadata
// (planner, main agent). outsideToolset marks tools that are not built in.
func (i *Interceptor) GateCritical(ctx context.Context, taskID, agentName, tool string, input []byte, outsideToolset bool) (bool, string) {
	return i.gateCritical(ctx, taskID, agentName, tool, input, outsideToolset, false)
}

// GateCriticalHook is GateCritical for the PreToolUse hook: an approval granted
// here also lets the tool layer's own gate pass for this one call.
func (i *Interceptor) GateCriticalHook(ctx context.Context, tool string, input []byte) (bool, string) {
	return i.gateCritical(ctx, "", "", tool, input, false, true)
}

func (i *Interceptor) gateCritical(ctx context.Context, taskID, agentName, tool string, input []byte, outsideToolset, grant bool) (bool, string) {
	if outsideToolset && i.isOperatorApproved(tool) {
		outsideToolset = false
	}
	cls, critical := ClassifyCritical(tool, input, outsideToolset)
	if !critical {
		return true, ""
	}
	if consumeToken(tool, input) {
		return true, "" // approved moments ago by the guard hook for this exact call
	}
	lang := locale.FromContext(ctx)
	// A user deny rule is stricter than the gate: block without asking.
	if dec, matched := i.Match(tool, input, lang); matched && dec.Action == "deny" {
		i.Log(ctx, ConvIDFromContext(ctx), dec, tool, input, "denied")
		return false, dec.Message
	}
	if ctx.Err() != nil {
		return false, "Work was cancelled"
	}

	if tid, an := taskInfoFromCtx(ctx); tid == "" && taskID != "" {
		ctx = WithTaskContext(ctx, taskID, firstNonEmpty(an, agentName), taskEmitFromCtx(ctx))
	}
	label := CategoryLabel(cls.Category)
	target := strings.Join(cls.Targets, ", ")
	msg := fmt.Sprintf("Critical action (%s): %s. Human approval required.", label, cls.Reason)
	dec := Decision{
		Action:   "ask",
		RuleName: "[Approval gate] " + label,
		Message:  msg,
		// Never time out into allow: wait until a reviewer decides or the task stops.
		TimeoutEnabled: false,
	}
	ok := i.handleCriticalAsk(ctx, dec, cls, target, tool, input)
	if ok && grant {
		grantToken(tool, input)
	}
	if !ok {
		return false, fmt.Sprintf("Human approval for this %s action was not granted (denied or task stopped). Do not retry it or work around it with a different command; continue with other in-scope work.", strings.ToLower(label))
	}
	return true, ""
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// handleCriticalAsk is HandleAsk for critical actions: it tags the pending record
// with category/target before the approval card appears, and records cancellations
// in the permanent approval log.
func (i *Interceptor) handleCriticalAsk(ctx context.Context, dec Decision, cls Classification, target, toolName string, input []byte) bool {
	convID := ConvIDFromContext(ctx)
	taskID, agentName := taskInfoFromCtx(ctx)
	audit := auditFor(ctx, dec, input, "pending")
	pendingID, err := i.db.CreateInterceptPending(0, convID, taskID, agentName, toolName, input, dec.Message, audit)
	if err != nil {
		return false // fail closed
	}
	if err := i.db.SetInterceptCritical(pendingID, string(cls.Category), target); err != nil {
		_, _ = i.db.ResolveIntercept(pendingID, "denied", "deny", "Approval gate could not record the request")
		return false
	}
	i.bindResult(ctx, pendingID, audit)
	ch := i.pending.add(pendingID)
	defer i.pending.remove(pendingID)
	if saved, err := i.db.GetInterceptDetail(pendingID); err == nil && saved != nil && saved.Status != "pending" {
		return saved.Status == "allowed"
	}

	detail, _ := json.Marshal(map[string]any{
		"pending_id": pendingID,
		"tool":       toolName,
		"input":      json.RawMessage(input),
		"category":   cls.Category,
		"target":     target,
		"reason":     cls.Reason,
	})
	activity := db.Activity{
		Kind:    "intercept_request",
		Summary: fmt.Sprintf("Tool %s requests approval for a critical action: %s (#%d)", toolName, CategoryLabel(cls.Category), pendingID),
		Detail:  string(detail),
	}
	if convID != 0 {
		_, _ = i.db.AppendConvActivity(convID, activity)
	} else if emit := taskEmitFromCtx(ctx); emit != nil {
		emit(activity)
	}

	select {
	case allowed := <-ch:
		return allowed
	case <-ctx.Done():
		reason := "Work was cancelled"
		resolved, _ := i.db.ResolveIntercept(pendingID, "denied", "deny", reason)
		if resolved {
			_ = i.db.SetInterceptDecidedBy(pendingID, "system")
			_ = i.db.AppendApprovalRecord(pendingID, "cancelled", db.Reviewer{Name: "system", Note: reason})
		}
		_ = i.db.CompleteIntercept(pendingID, audit.RunID, audit.ToolUseID, "not_executed", "Work was cancelled before execution", false)
		return false
	}
}

// DecideBy resolves a pending request on behalf of a named reviewer and writes
// the decision to the permanent approval log. Critical requests require a name.
func (i *Interceptor) DecideBy(pendingID int64, allowed bool, rv db.Reviewer) error {
	rv.Name = strings.TrimSpace(rv.Name)
	p, err := i.db.GetInterceptPending(pendingID)
	if err != nil {
		return err
	}
	if p == nil || p.Status != "pending" {
		return ErrAlreadyDecided
	}
	if p.Category != "" && rv.Name == "" {
		return ErrReviewerRequired
	}
	status, action, decision := "denied", "deny", "denied"
	reason := locale.Text(locale.ServerDefault(), "Human denied execution")
	if allowed {
		status, action, decision = "allowed", "allow", "approved"
		reason = locale.Text(locale.ServerDefault(), "Human allowed execution")
	}
	resolved, err := i.db.ResolveIntercept(pendingID, status, action, reason)
	if err != nil {
		return err
	}
	if !resolved {
		return ErrAlreadyDecided
	}
	_ = i.db.SetInterceptDecidedBy(pendingID, rv.Name)
	if err := i.db.AppendApprovalRecord(pendingID, decision, rv); err != nil {
		// The decision stands, but an unlogged approval must not run: deny instead.
		if allowed {
			i.pending.resolve(pendingID, false)
			return fmt.Errorf("approval log write failed; the action was not run: %w", err)
		}
	}
	i.pending.resolve(pendingID, allowed)
	return nil
}

// StopTaskApprovals denies every undecided request of a task (Stop control).
// It returns how many were denied.
func (i *Interceptor) StopTaskApprovals(taskID, by string) int {
	ids, err := i.db.ListPendingTaskIntercepts(taskID)
	if err != nil {
		return 0
	}
	n := 0
	for _, id := range ids {
		resolved, err := i.db.ResolveIntercept(id, "denied", "deny", "Task stopped by operator")
		if err != nil || !resolved {
			continue
		}
		_ = i.db.SetInterceptDecidedBy(id, by)
		_ = i.db.AppendApprovalRecord(id, "stopped", db.Reviewer{Name: by, Note: "Task stopped"})
		i.pending.resolve(id, false)
		n++
	}
	return n
}
