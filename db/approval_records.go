package db

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// ApprovalRecord is one row of the append-only approval_records log.
type ApprovalRecord struct {
	ID             int64           `json:"id"`
	PendingID      int64           `json:"pending_id"`
	TaskID         string          `json:"task_id"`
	ConversationID *int64          `json:"conversation_id"`
	AgentName      string          `json:"agent_name"`
	ToolName       string          `json:"tool_name"`
	ToolInput      json.RawMessage `json:"tool_input"`
	Category       string          `json:"category"`
	Target         string          `json:"target"`
	Reason         string          `json:"reason"`
	Decision       string          `json:"decision"` // approved|denied|timeout|cancelled|stopped
	DecidedBy      string          `json:"decided_by"`
	DecidedIP      string          `json:"decided_ip"`
	Note           string          `json:"note"`
	RequestedAt    time.Time       `json:"requested_at"`
	DecidedAt      time.Time       `json:"decided_at"`
}

// Reviewer identifies who decided an approval request.
type Reviewer struct {
	Name string
	IP   string
	Note string
}

// SetInterceptCritical tags a pending row with its critical category and target.
func (d *DB) SetInterceptCritical(id int64, category, target string) error {
	_, err := d.Exec(`UPDATE intercept_pending SET category=$2, target=$3 WHERE id=$1`, id, category, target)
	return err
}

// SetInterceptDecidedBy stamps the reviewer on a decided row.
func (d *DB) SetInterceptDecidedBy(id int64, by string) error {
	_, err := d.Exec(`UPDATE intercept_pending SET decided_by=$2 WHERE id=$1`, id, by)
	return err
}

// AppendApprovalRecord copies the request from intercept_pending and appends one
// permanent decision row. It reads the pending row in the same statement so the
// record reflects exactly what was approved.
func (d *DB) AppendApprovalRecord(pendingID int64, decision string, rv Reviewer) error {
	res, err := d.Exec(`
INSERT INTO approval_records(pending_id, task_id, conversation_id, agent_name, tool_name, tool_input,
                             category, target, reason, decision, decided_by, decided_ip, note, requested_at)
SELECT id, COALESCE(task_id,''), conversation_id, agent_name, tool_name, tool_input,
       category, target, reason, $2, $3, $4, $5, created_at
  FROM intercept_pending WHERE id=$1`,
		pendingID, decision, rv.Name, rv.IP, rv.Note)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return fmt.Errorf("approval record: pending request %d not found", pendingID)
	}
	return nil
}

// ApprovalRecordFilter narrows ListApprovalRecords. Empty fields match all.
type ApprovalRecordFilter struct {
	TaskID   string
	Category string
	Decision string
}

// ListApprovalRecords returns one 1-based page of approval records, newest first,
// plus the total matching count.
func (d *DB) ListApprovalRecords(page, size int, f ApprovalRecordFilter) ([]ApprovalRecord, int, error) {
	if page < 1 {
		page = 1
	}
	if size <= 0 || size > 200 {
		size = 50
	}
	var conds []string
	var args []any
	add := func(col, v string) {
		if v != "" {
			args = append(args, v)
			conds = append(conds, fmt.Sprintf("%s=$%d", col, len(args)))
		}
	}
	add("task_id", f.TaskID)
	add("category", f.Category)
	add("decision", f.Decision)
	where := ""
	if len(conds) > 0 {
		where = " WHERE " + strings.Join(conds, " AND ")
	}
	var total int
	if err := d.QueryRow(`SELECT COUNT(*) FROM approval_records`+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	args = append(args, size, (page-1)*size)
	rows, err := d.Query(fmt.Sprintf(`SELECT id, pending_id, task_id, conversation_id, agent_name, tool_name, tool_input,
       category, target, reason, decision, decided_by, decided_ip, note, requested_at, decided_at
  FROM approval_records%s ORDER BY decided_at DESC, id DESC LIMIT $%d OFFSET $%d`, where, len(args)-1, len(args)), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []ApprovalRecord{}
	for rows.Next() {
		var r ApprovalRecord
		if err := rows.Scan(&r.ID, &r.PendingID, &r.TaskID, &r.ConversationID, &r.AgentName, &r.ToolName, &r.ToolInput,
			&r.Category, &r.Target, &r.Reason, &r.Decision, &r.DecidedBy, &r.DecidedIP, &r.Note, &r.RequestedAt, &r.DecidedAt); err != nil {
			return nil, 0, err
		}
		out = append(out, r)
	}
	return out, total, rows.Err()
}

// ListPendingTaskIntercepts returns the ids of a task's undecided requests.
func (d *DB) ListPendingTaskIntercepts(taskID string) ([]int64, error) {
	rows, err := d.Query(`SELECT id FROM intercept_pending WHERE task_id=$1 AND status='pending' ORDER BY id`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
