package server

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"

	actool "github.com/Autumn-27/norma/tool"
	"github.com/cskwork/scopeweaver/agent"
	"github.com/cskwork/scopeweaver/db"
	"github.com/cskwork/scopeweaver/intercept"
	"github.com/cskwork/scopeweaver/locale"
)

// wireCriticalGate installs the human approval gate for critical actions into the
// agent tool layer (see intercept/critical.go). It fails closed: if the
// interceptor is unavailable every critical action is blocked.
func (s *Server) wireCriticalGate() {
	ic := s.m.interceptor
	pg := s.m.pg
	var platformOnce sync.Once
	var platform map[string]bool
	isPlatform := func(name string) bool {
		platformOnce.Do(func() {
			platform = map[string]bool{}
			var tools []actool.CoreTool
			if s.m.traffic != nil { // traffic tools, whether or not capture is on right now
				tools = append(tools, s.m.traffic.Tools(locale.ServerDefault())...)
			}
			tools = append(tools, s.orchestrationTools()...)
			tools = append(tools, s.findingRetestTools()...)
			tools = append(tools, s.platformTools()...)
			for _, t := range tools {
				platform[t.Name()] = true
			}
		})
		return platform[name]
	}
	agent.CriticalGate = func(ctx context.Context, agentKey, tool string, input json.RawMessage, inBase bool) (bool, string) {
		outside := !inBase && tool != "Skill" && !isPlatform(tool) && !isSystemTool(pg, tool)
		if ic == nil {
			if _, critical := intercept.ClassifyCritical(tool, input, outside); critical {
				return false, "the approval gate is unavailable, so critical actions are blocked"
			}
			return true, ""
		}
		taskID := ""
		if ri := agent.RunInfoFrom(ctx); ri.TaskID > 0 {
			taskID = strconv.FormatInt(ri.TaskID, 10)
		}
		return ic.GateCritical(ctx, taskID, agentKey, tool, input, outside)
	}
}

// isSystemTool reports whether a non-base tool is a platform-shipped host tool
// (traffic, orchestration, ...). MCP tools and operator-defined custom tools are
// outside the pre-approved toolset.
func isSystemTool(pg *db.DB, name string) bool {
	if strings.HasPrefix(name, "mcp__") || pg == nil {
		return false
	}
	t, err := pg.GetTool(name)
	return err == nil && t != nil && t.System
}

// requestIP returns the caller's address for the approval log.
func requestIP(r *http.Request) string {
	if xf := r.Header.Get("X-Forwarded-For"); xf != "" {
		return strings.TrimSpace(strings.Split(xf, ",")[0])
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// GET /api/approval-records?task_id=&category=&decision=&page=&size=
func (s *Server) listApprovalRecords(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	page, _ := strconv.Atoi(q.Get("page"))
	size, _ := strconv.Atoi(q.Get("size"))
	items, total, err := s.m.pg.ListApprovalRecords(page, size, db.ApprovalRecordFilter{
		TaskID: q.Get("task_id"), Category: q.Get("category"), Decision: q.Get("decision"),
	})
	if err != nil {
		writeError(w, 500, err)
		return
	}
	writeJSON(w, 200, map[string]any{"items": items, "total": total})
}

// GET /api/intercept/critical-categories
func (s *Server) listCriticalCategories(w http.ResponseWriter, _ *http.Request) {
	out := make([]map[string]string, 0, len(intercept.AllCategories))
	for _, c := range intercept.AllCategories {
		out = append(out, map[string]string{"key": string(c), "label": intercept.CategoryLabel(c)})
	}
	writeJSON(w, 200, map[string]any{"categories": out})
}

// GET /api/intercept/approved-tools
func (s *Server) getApprovedTools(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, 200, map[string]any{"tools": s.m.interceptor.GetApprovedTools()})
}

// PUT /api/intercept/approved-tools  {"tools": ["mcp__browser__navigate"]}
func (s *Server) setApprovedTools(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Tools []string `json:"tools"`
	}
	if err := decode(r, &req); err != nil {
		writeError(w, 400, err)
		return
	}
	if err := s.m.interceptor.SetApprovedTools(req.Tools); err != nil {
		writeError(w, 500, err)
		return
	}
	writeJSON(w, 200, map[string]any{"tools": s.m.interceptor.GetApprovedTools()})
}

func isReviewerErr(err error) bool { return errors.Is(err, intercept.ErrReviewerRequired) }
