package node

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
)

// Recovery selectors use the existing query input so cached clients need no new
// arguments. Ordinary project queries keep their original substring semantics.
// Before is a caller-owned keyset cursor, never a server-side acknowledgement.
type ContextSelector struct {
	Kind, ID, Before string
}

func (s ContextSelector) Query() string {
	q := s.Kind + ":" + s.ID
	if s.Before != "" {
		q += " before:" + s.Before
	}
	return q
}

func ParseContextSelector(query string) (ContextSelector, bool, error) {
	var s ContextSelector
	if len(query) > 1024 {
		return s, false, fail("input_too_large", "query exceeds 1024 bytes")
	}
	fields := strings.Fields(query)
	if len(fields) == 0 {
		return s, false, nil
	}
	kind, value, _ := strings.Cut(fields[0], ":")
	if kind != "work" && kind != "operation" && kind != "job" {
		if len(query) > 256 {
			return s, false, fail("input_too_large", "project query exceeds 256 bytes")
		}
		return s, false, nil
	}
	s = ContextSelector{Kind: kind, ID: value}
	if value == "" || len(value) > 512 || len(fields) > 2 {
		return s, true, fail("invalid_recovery_query", "use work:<id> [before:<operation_id>], operation:<id>, or job:<id>")
	}
	if len(fields) == 2 {
		if kind != "work" || !strings.HasPrefix(fields[1], "before:") {
			return s, true, fail("invalid_recovery_query", "before:<operation_id> is only supported for work recovery")
		}
		s.Before = strings.TrimPrefix(fields[1], "before:")
		if err := validOperation(s.Before); err != nil {
			return s, true, err
		}
	}
	if kind == "operation" {
		if err := validOperation(value); err != nil {
			return s, true, err
		}
	}
	return s, true, nil
}

const recoveryGuidance = "Missing write tools do not determine earlier task outcomes. Recover the original work/operation and inspect job_read before reporting blocked or resubmitting. Intent done means recorded, not command success. Exit 0 is not deployment acceptance. Checkpoints are model-authored; inspect their evidence. Readers never consume another reader's receipt."

func recoveryHelp() Result {
	return Result{"work": "context query=work:<work_id>", "operation": "context query=operation:<operation_id>", "job": "context query=job:<job_id>", "pagination": "Follow operations.next_action verbatim; each reader owns its cursor", "gateway": "Use a pinned rn1 work handle; operation/job lookup requires explicit node_id", "guidance": recoveryGuidance, "scope": "coding operations; desktop actions retain their separate observation/operation store"}
}

func (n *Node) recoverContext(ctx context.Context, in ContextInput, s ContextSelector) (Result, error) {
	workID := s.ID
	var selected Result
	var err error
	switch s.Kind {
	case "operation":
		selected, err = n.operationReceipt(ctx, s.ID)
		if err == nil {
			workID, _ = selected["work_id"].(string)
		}
	case "job":
		err = n.DB.QueryRowContext(ctx, "SELECT work_id FROM jobs WHERE id=?", s.ID).Scan(&workID)
		if errors.Is(err, sql.ErrNoRows) {
			err = fail("job_not_found", "job_id is unknown on this node")
		}
		if err == nil {
			var job Job
			job, err = n.getJob(ctx, workID, s.ID)
			if err == nil {
				selected, err = n.jobTail(ctx, job)
			}
		}
	}
	if err != nil {
		return nil, err
	}
	out, err := n.baselineView(ctx, workID, in.Detail, nil)
	if err != nil {
		return nil, err
	}
	page, err := n.operationPage(ctx, workID, s.Before, in.Detail)
	if err != nil {
		return nil, err
	}
	out["operations"] = page
	if selected != nil {
		out["selected_"+s.Kind] = selected
	}
	out["node_id"], out["instance_id"], out["version"] = n.NodeID, n.InstanceID, Version
	out["build"] = RuntimeBuild()
	out["read_only_recovery"] = true
	out["observed_at_ms"] = now()
	out["recovery_help"] = recoveryHelp()
	out["history"] = Result{"expand": Result{"tool": "context", "arguments": ContextInput{Query: ContextSelector{Kind: "work", ID: workID}.Query(), Detail: "full", NodeID: n.NodeID}}}
	out["recovery"].(Result)["guidance"] = recoveryGuidance
	return out, nil
}

// Reading receipts does not create works, operations, jobs, traces or leases.
// Close SQL rows before querying jobs: the node deliberately has one connection.
func (n *Node) operationPage(ctx context.Context, workID, before, detail string) (Result, error) {
	limit := 8
	if detail == "full" {
		limit = 20
	}
	query := "SELECT id FROM operations WHERE work_id=?"
	args := []any{workID}
	if before != "" {
		var created int64
		err := n.DB.QueryRowContext(ctx, "SELECT created FROM operations WHERE work_id=? AND id=?", workID, before).Scan(&created)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fail("invalid_recovery_cursor", "cursor operation must belong to this work")
		}
		if err != nil {
			return nil, err
		}
		query += " AND (created<? OR (created=? AND id<?))"
		args = append(args, created, created, before)
	}
	query += " ORDER BY created DESC,id DESC LIMIT ?"
	args = append(args, limit+1)
	rows, err := n.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	ids := []string{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	more := len(ids) > limit
	if more {
		ids = ids[:limit]
	}
	items := []Result{}
	for _, id := range ids {
		r, err := n.operationReceipt(ctx, id)
		if err != nil {
			return nil, err
		}
		items = append(items, r)
	}
	out := Result{"items": items, "has_more": more, "next_action": nil, "source": "server_observed", "ordering": "created_at_ms DESC, operation_id DESC", "atomic_snapshot": false, "guidance": recoveryGuidance}
	if more {
		out["next_action"] = Result{"tool": "context", "arguments": ContextInput{Query: ContextSelector{Kind: "work", ID: workID, Before: ids[len(ids)-1]}.Query(), Detail: detail, NodeID: n.NodeID}}
	}
	return out, nil
}

func (n *Node) operationReceipt(ctx context.Context, operationID string) (Result, error) {
	const budget = 8192
	var workID, kind, state, saved, requestID string
	var created, size int64
	err := n.DB.QueryRowContext(ctx, `SELECT o.work_id,o.kind,o.state,o.created,
		substr(o.result,1,8193),length(CAST(o.result AS BLOB)),COALESCE(t.request_id,'')
		FROM operations o LEFT JOIN operation_traces t ON t.operation_id=o.id WHERE o.id=?`, operationID).Scan(&workID, &kind, &state, &created, &saved, &size, &requestID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fail("operation_not_found", "operation was not found in this node's retained coding-operation store; this does not prove it was never executed elsewhere")
	}
	if err != nil {
		return nil, err
	}
	r := Result{"operation_id": operationID, "work_id": workID, "kind": kind, "intent_state": state, "created_at_ms": created, "source": "server_observed", "outcome_status": "unknown", "origin_request_id": requestID, "origin_trace_available": requestID != ""}
	if state != "done" {
		r["guidance"] = "Unfinished intent may already have side effects; inspect files/jobs and do not replay."
		return r, nil
	}
	if size > budget || len(saved) > budget {
		r["result_omitted"], r["result_bytes"] = true, size
		r["guidance"] = "Recorded result exceeds receipt budget; inspect referenced files/jobs. No success is inferred."
		return r, nil
	}
	var o outcome
	if err = json.Unmarshal([]byte(saved), &o); err != nil || (o.Data == nil && o.Error == nil) {
		r["guidance"] = "Recorded result is absent or invalid; no success is inferred."
		return r, nil
	}
	if o.Data != nil {
		r["result"] = o.Data
	}
	if o.Error != nil {
		r["error"] = o.Error
		r["outcome_status"] = "recorded_error"
		return r, nil
	}
	r["outcome_status"] = "result_recorded"
	if kind == "exec" {
		jid, _ := o.Data["job_id"].(string)
		j, err := n.getJob(ctx, workID, jid)
		if err != nil {
			r["outcome_status"], r["job_error"] = "unknown", ErrorResult(err)
			return r, nil
		}
		r["job_id"], r["job"] = jid, j.result()
		r["outcome_status"] = j.observedState()
		r["next_action"] = Result{"tool": "job_read", "arguments": JobReadInput{WorkID: workID, JobID: jid, MaxBytes: 8192}}
	}
	return r, nil
}

// request IDs are correlation labels, not authenticated actor/agent identities.
type operationTraceKey struct{}

func WithOperationRequestID(ctx context.Context, requestID string) context.Context {
	return context.WithValue(ctx, operationTraceKey{}, requestID)
}

func recordOperationTrace(ctx context.Context, tx *sql.Tx, operationID string) error {
	requestID, _ := ctx.Value(operationTraceKey{}).(string)
	if requestID == "" {
		return nil // legacy/direct caller: never invent an original request ID
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO operation_traces(operation_id,request_id) VALUES(?,?)", operationID, requestID)
	return err
}

func (n *Node) jobOrigin(ctx context.Context, workID, jobID string) (Result, error) {
	var operationID, requestID string
	err := n.DB.QueryRowContext(ctx, `SELECT o.id,COALESCE(t.request_id,'') FROM operations o
		LEFT JOIN operation_traces t ON t.operation_id=o.id
		WHERE o.kind='exec' AND json_valid(o.result) AND json_extract(o.result,'$.data.job_id')=? AND o.work_id=? LIMIT 1`, jobID, workID).Scan(&operationID, &requestID)
	if errors.Is(err, sql.ErrNoRows) {
		return Result{"origin_trace_available": false}, nil
	}
	if err != nil {
		return nil, err
	}
	return Result{"operation_id": operationID, "origin_request_id": requestID, "origin_trace_available": requestID != ""}, nil
}
