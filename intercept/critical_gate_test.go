package intercept

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/cskwork/scopeweaver/db"
	"github.com/cskwork/scopeweaver/internal/dbtest"
)

func gateTestDB(t *testing.T) *db.DB {
	t.Helper()
	d, err := db.Open(dbtest.DSN(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func waitPending(t *testing.T, d *db.DB, taskID string) int64 {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		ids, err := d.ListPendingTaskIntercepts(taskID)
		if err != nil {
			t.Fatal(err)
		}
		if len(ids) == 1 {
			return ids[0]
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("no pending approval appeared")
	return 0
}

type gateResult struct {
	ok  bool
	msg string
}

func TestCriticalGateApproveDenyStopAndAuditLog(t *testing.T) {
	d := gateTestDB(t)
	ic := New(d)
	taskID := fmt.Sprintf("gate-test-%d", time.Now().UnixNano())

	// An allow rule must not wave a critical call through.
	rule, err := d.CreateInterceptRule("test allow sqlmap", "tool_input", "string", "sqlmap", "allow", "", 1000, true, false, 0, "deny")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteInterceptRule(rule.ID) })
	ic.Invalidate()

	run := func(cmd string) chan gateResult {
		ch := make(chan gateResult, 1)
		go func() {
			ok, msg := ic.GateCritical(context.Background(), taskID, "worker", "Bash", bash(cmd), false)
			ch <- gateResult{ok, msg}
		}()
		return ch
	}

	// Routine recon passes without any record.
	if ok, _ := ic.GateCritical(context.Background(), taskID, "worker", "Bash", bash("nmap -sV example.com"), false); !ok {
		t.Fatal("routine recon was gated")
	}

	// 1) Approve, with the reviewer name required.
	ch := run("sqlmap -u https://shop.example.com/?id=1 --batch")
	id := waitPending(t, d, taskID)
	p, err := d.GetInterceptPending(id)
	if err != nil || p == nil {
		t.Fatal(err)
	}
	if p.Category != string(CatExploitation) || p.Target != "shop.example.com" {
		t.Fatalf("pending row category/target = %q/%q", p.Category, p.Target)
	}
	if err := ic.DecideBy(id, true, db.Reviewer{}); !errors.Is(err, ErrReviewerRequired) {
		t.Fatalf("decide without reviewer: %v", err)
	}
	if err := ic.DecideBy(id, true, db.Reviewer{Name: "alice", IP: "10.9.9.9", Note: "in RoE"}); err != nil {
		t.Fatal(err)
	}
	if r := <-ch; !r.ok {
		t.Fatalf("approved call blocked: %s", r.msg)
	}
	if err := ic.DecideBy(id, false, db.Reviewer{Name: "bob"}); !errors.Is(err, ErrAlreadyDecided) {
		t.Fatalf("second decision: %v", err)
	}

	// 2) Deny.
	ch = run("hydra -l admin -P rockyou.txt ssh://10.0.0.5")
	id = waitPending(t, d, taskID)
	if err := ic.DecideBy(id, false, db.Reviewer{Name: "bob"}); err != nil {
		t.Fatal(err)
	}
	if r := <-ch; r.ok {
		t.Fatal("denied call ran")
	}

	// 3) Stop control denies what is still waiting.
	ch = run("curl -X PATCH https://api.example.com/users/1 -d role=admin")
	waitPending(t, d, taskID)
	if n := ic.StopTaskApprovals(taskID, "operator"); n != 1 {
		t.Fatalf("stop denied %d approvals, want 1", n)
	}
	if r := <-ch; r.ok {
		t.Fatal("call ran after stop")
	}

	// 4) Context cancellation denies.
	ctx, cancel := context.WithCancel(context.Background())
	ch2 := make(chan bool, 1)
	go func() {
		ok, _ := ic.GateCritical(ctx, taskID, "worker", "Bash", bash("masscan -p1-65535 10.0.0.0/24"), false)
		ch2 <- ok
	}()
	waitPending(t, d, taskID)
	cancel()
	if <-ch2 {
		t.Fatal("call ran after cancellation")
	}

	recs, total, err := d.ListApprovalRecords(1, 50, db.ApprovalRecordFilter{TaskID: taskID})
	if err != nil {
		t.Fatal(err)
	}
	if total != 4 {
		t.Fatalf("approval records = %d, want 4", total)
	}
	got := map[string]db.ApprovalRecord{}
	for _, r := range recs {
		got[r.Decision] = r
	}
	if a := got["approved"]; a.DecidedBy != "alice" || a.DecidedIP != "10.9.9.9" || a.Category != string(CatExploitation) || a.Target != "shop.example.com" {
		t.Fatalf("approved record = %+v", a)
	}
	if got["denied"].Category != string(CatCredentialAtk) || got["stopped"].Category != string(CatDestructive) || got["cancelled"].Category != string(CatHighVolume) {
		t.Fatalf("records = %+v", recs)
	}

	// The log is append-only.
	if _, err := d.Exec(`UPDATE approval_records SET decided_by='mallory' WHERE task_id=$1`, taskID); err == nil {
		t.Fatal("approval record update allowed")
	}
	if _, err := d.Exec(`DELETE FROM approval_records WHERE task_id=$1`, taskID); err == nil {
		t.Fatal("approval record delete allowed")
	}
	_, _ = d.Exec(`DELETE FROM intercept_pending WHERE task_id=$1`, taskID)
}

func TestCriticalGateDenyRuleBlocksWithoutAsking(t *testing.T) {
	d := gateTestDB(t)
	ic := New(d)
	taskID := fmt.Sprintf("gate-deny-%d", time.Now().UnixNano())
	rule, err := d.CreateInterceptRule("test deny hydra", "tool_input", "string", "hydra", "deny", "no brute force", 1000, true, false, 0, "deny")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteInterceptRule(rule.ID) })
	ic.Invalidate()
	ok, msg := ic.GateCritical(context.Background(), taskID, "worker", "Bash", bash("hydra -l a -P p.txt ftp://10.0.0.1"), false)
	if ok || msg != "no brute force" {
		t.Fatalf("deny rule: ok=%v msg=%q", ok, msg)
	}
	if ids, _ := d.ListPendingTaskIntercepts(taskID); len(ids) != 0 {
		t.Fatal("deny rule created a pending approval")
	}
}

func TestCriticalGateOperatorApprovedTool(t *testing.T) {
	d := gateTestDB(t)
	ic := New(d)
	prev := ic.GetApprovedTools()
	t.Cleanup(func() { _ = ic.SetApprovedTools(prev) })
	if err := ic.SetApprovedTools([]string{"mcp__browser__navigate"}); err != nil {
		t.Fatal(err)
	}
	ok, _ := ic.GateCritical(context.Background(), "", "worker", "mcp__browser__navigate", []byte(`{"url":"https://example.com"}`), true)
	if !ok {
		t.Fatal("operator-approved tool was gated")
	}
}
