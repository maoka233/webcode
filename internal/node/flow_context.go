package node

import (
	"context"
	"strings"
)

func normalizedDetail(detail string) string {
	if detail == "full" {
		return "full"
	}
	return "compact"
}
func validateDetailRules(detail string, known map[string]string) error {
	if detail != "" && detail != "compact" && detail != "full" {
		return fail("invalid_detail", "detail must be compact or full")
	}
	if len(known) > 128 {
		return fail("invalid_known_rules", "at most 128 known rule hashes")
	}
	for p, h := range known {
		if len(p) == 0 || len(p) > 4096 || len(h) != 64 {
			return fail("invalid_known_rules", "known_rules maps rule paths to 64-character lowercase SHA256")
		}
		for _, c := range h {
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
				return fail("invalid_known_rules", "invalid SHA256")
			}
		}
	}
	return nil
}

// Caller opt-in, never server-side 'already sent' memory: a new conversation
// omitting known_rules gets every applicable rule again. Truncated rules are
// never elided because the unseen suffix is not covered by the delivered hash.
func compactRules(out Result, known map[string]string) {
	rules, ok := out["rules"].([]Result)
	if !ok {
		return
	}
	for _, r := range rules {
		p, _ := r["path"].(string)
		h, _ := r["sha256"].(string)
		if h != "" && known[p] == h && r["truncated"] != true {
			delete(r, "content")
			r["unchanged"] = true
		}
	}
}
func (n *Node) baselineView(ctx context.Context, workID, detail string, known map[string]string) (Result, error) {
	out, err := n.Baseline(ctx, workID)
	if err != nil {
		return nil, err
	}
	compactRules(out, known)
	out["detail"] = normalizedDetail(detail)
	if detail == "full" {
		return out, nil
	}
	jobs, _ := out["jobs"].([]Result)
	checkpoints, _ := out["checkpoints"].([]Result)
	// Active state and the latest finished job already occur in recovery.
	delete(out, "jobs")
	if len(checkpoints) > 1 {
		out["checkpoints"] = checkpoints[:1]
	}
	if r, ok := out["recovery"].(Result); ok {
		delete(r, "recent_operations")
	}
	out["history"] = Result{"recent_jobs_available": len(jobs), "checkpoints_available": len(checkpoints), "bounded_counts": true, "expand": Result{"tool": "workspace_open", "arguments": OpenInput{WorkID: workID, Detail: "full"}}}
	return out, nil
}
func (n *Node) contextJobs(ctx context.Context, query, detail string) ([]Result, bool, error) {
	limit := 3
	if detail == "full" {
		limit = 30
	}
	// Filter jobs using the same project/goal query as work discovery. Keep active
	// jobs first, even if newer completed jobs would otherwise bury them.
	columns := "j." + strings.ReplaceAll(jobColumns, ",", ",j.")
	rows, err := n.DB.QueryContext(ctx, "SELECT "+columns+" FROM jobs j JOIN works w ON w.id=j.work_id JOIN workspaces s ON s.id=w.workspace_id WHERE instr(lower(w.goal),lower(?))>0 OR instr(lower(s.path),lower(?))>0 ORDER BY CASE WHEN j.state IN ('succeeded','failed','cancelled','timed_out') THEN 1 ELSE 0 END,j.created DESC,j.id LIMIT ?", query, query, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	out := []Result{}
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, false, err
		}
		r := j.result()
		if detail != "full" {
			r = Result{"job_id": j.ID, "work_id": j.WorkID, "state": j.observedState(), "exit_code": j.ExitCode, "successful": j.State == "succeeded", "interactive": j.Interactive}
			if j.Error != "" {
				r["error_message"] = j.Error
			}
		}
		out = append(out, r)
	}
	if err = rows.Err(); err != nil {
		return nil, false, err
	}
	more := len(out) > limit
	if more {
		out = out[:limit]
	}
	return out, more, nil
}
