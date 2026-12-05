package node

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestReceiptSelectorCompatibilityAndValidation(t *testing.T) {
	for _, q := range []string{"", "webcode", "/Users/me/project", "project:demo"} {
		_, selected, err := ParseContextSelector(q)
		if selected || err != nil {
			t.Fatalf("ordinary query changed: %q %v", q, err)
		}
	}
	for _, q := range []string{"work:work_abc", "work:rn1:mac:inst_abc:work_abc before:old-operation", "operation:op-1", "job:job_1"} {
		s, selected, err := ParseContextSelector(q)
		if !selected || err != nil || s.Query() != q {
			t.Fatalf("bad selector %q: %#v %v", q, s, err)
		}
	}
	for _, q := range []string{"work:", "operation:", "work:x before:", "job:x before:op", "work:x extra", "work:x before:a extra", strings.Repeat("x", 257), strings.Repeat("x", 1025)} {
		if _, _, err := ParseContextSelector(q); err == nil {
			t.Fatalf("accepted %q", q)
		}
	}
}

func TestReceiptRecoveryIsReadOnlyAndPreservesWriteEvidence(t *testing.T) {
	n := testNode(t)
	w := openWork(t, n, filepath.Join(n.Root, "project"), "open")
	written := put(t, n, w, "write-original", "result.txt", "verified content")
	if _, err := n.Checkpoint(bg, CheckpointInput{WorkID: w.ID, OperationID: "cp", Summary: "claimed deployment", NextStep: "verify", Evidence: []string{"result.txt"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := n.DB.Exec("PRAGMA query_only=ON"); err != nil {
		t.Fatal(err)
	}
	r, err := n.Context(bg, ContextInput{Query: "operation:write-original"})
	if err != nil {
		t.Fatal(err)
	}
	if r["read_only_recovery"] != true || r["work"].(Work).ID != w.ID {
		t.Fatalf("wrong recovery %#v", r)
	}
	op := r["selected_operation"].(Result)
	if op["result"].(Result)["sha256"] != written["sha256"] || op["outcome_status"] != "result_recorded" {
		t.Fatalf("write evidence missing: %#v", op)
	}
	if op["origin_trace_available"] != false {
		t.Fatal("invented historical request")
	}
	if r["history"].(Result)["expand"].(Result)["tool"] != "context" {
		t.Fatal("read-only recovery depends on write tool")
	}
	if r["checkpoints"].([]Result)[0]["source"] != "model_authored; revalidate against current files and job exit codes" {
		t.Fatal("checkpoint promoted to verified result")
	}
	for i := 0; i < 2; i++ {
		if _, err = n.Context(bg, ContextInput{Query: "work:" + w.ID}); err != nil {
			t.Fatal(err)
		}
	}
}

func seedReceipt(t *testing.T, n *Node, w Work, id, kind, state, saved string, created int64) {
	t.Helper()
	if _, err := n.DB.Exec("INSERT INTO operations(id,work_id,kind,fingerprint,state,result,created) VALUES(?,?,?,'fixture',?,?,?)", id, w.ID, kind, state, saved, created); err != nil {
		t.Fatal(err)
	}
}

func TestReceiptPaginationTieBreakAndIndependentReaders(t *testing.T) {
	n := testNode(t)
	w := openWork(t, n, filepath.Join(n.Root, "project"), "open")
	for i := 0; i < 24; i++ {
		seedReceipt(t, n, w, fmt.Sprintf("item-%02d", i), "write", "done", encodeOutcome(Result{"path": fmt.Sprintf("file-%d", i)}, nil), 100)
	}
	first, err := n.Context(bg, ContextInput{Query: "work:" + w.ID})
	if err != nil {
		t.Fatal(err)
	}
	page := first["operations"].(Result)
	if page["has_more"] != true || len(page["items"].([]Result)) != 8 {
		t.Fatalf("bad page %#v", page)
	}
	seen := map[string]bool{}
	for _, item := range page["items"].([]Result) {
		seen[item["operation_id"].(string)] = true
	}
	seedReceipt(t, n, w, "newer-during-pagination", "write", "done", encodeOutcome(Result{"path": "new"}, nil), now()+1000)
	for page["has_more"] == true {
		in := page["next_action"].(Result)["arguments"].(ContextInput)
		a, err := n.Context(bg, in)
		if err != nil {
			t.Fatal(err)
		}
		b, err := n.Context(bg, in)
		if err != nil {
			t.Fatal(err)
		}
		page = a["operations"].(Result)
		if marshal(page) != marshal(b["operations"]) {
			t.Fatal("a reader consumed another reader's page")
		}
		for _, item := range page["items"].([]Result) {
			id := item["operation_id"].(string)
			if seen[id] {
				t.Fatal("duplicate", id)
			}
			seen[id] = true
		}
	}
	if len(seen) != 25 || seen["newer-during-pagination"] {
		t.Fatalf("keyset changed: %#v", seen)
	}
}

func TestReceiptCursorNeverCrossesWork(t *testing.T) {
	n := testNode(t)
	a := openWork(t, n, filepath.Join(n.Root, "a"), "open-a")
	_ = openWork(t, n, filepath.Join(n.Root, "b"), "open-b")
	_, err := n.Context(bg, ContextInput{Query: "work:" + a.ID + " before:open-b"})
	code(t, err, "invalid_recovery_cursor")
	_, err = n.Context(bg, ContextInput{Query: "operation:missing"})
	code(t, err, "operation_not_found")
	_, err = n.Context(bg, ContextInput{Query: "job:missing"})
	code(t, err, "job_not_found")
	_, err = n.Context(bg, ContextInput{Query: "work:" + a.ID, NodeID: "wrong"})
	code(t, err, "node_mismatch")
}

func TestReceiptUnknownInvalidLargeAndPartialOutcomes(t *testing.T) {
	n := testNode(t)
	w := openWork(t, n, filepath.Join(n.Root, "p"), "open")
	cases := []struct{ id, state, saved, want string }{
		{"pending", "pending", "", "unknown"},
		{"malformed", "done", "{", "unknown"},
		{"empty", "done", "{}", "unknown"},
		{"large", "done", encodeOutcome(Result{"value": strings.Repeat("界", 9000)}, nil), "unknown"},
		{"partial", "done", encodeOutcome(Result{"applied_count": 1, "state": "partial_or_unknown"}, &Fault{Code: "write_failed", Message: "late error"}), "recorded_error"},
	}
	for _, tc := range cases {
		seedReceipt(t, n, w, tc.id, "edit", tc.state, tc.saved, 1)
		r, err := n.operationReceipt(bg, tc.id)
		if err != nil {
			t.Fatal(err)
		}
		if r["outcome_status"] != tc.want {
			t.Fatalf("%s: %#v", tc.id, r)
		}
		if tc.id == "partial" && r["result"].(Result)["applied_count"] != float64(1) {
			t.Fatal("partial evidence discarded")
		}
		if tc.id == "large" && r["result_omitted"] != true {
			t.Fatal("unbounded recorded result")
		}
	}
}

func TestReceiptOriginSurvivesRetryAndIsNotCurrentRequest(t *testing.T) {
	n := testNode(t)
	w := openWork(t, n, filepath.Join(n.Root, "p"), "open")
	a := strings.Repeat("a", 32)
	b := strings.Repeat("b", 32)
	in := ExecInput{WorkID: w.ID, OperationID: "exec-once", Command: "printf test", WaitMS: 1}
	// The fixture has no executable runner, so the admitted job must report
	// failure rather than treating its done intent as successful execution.
	first, err := n.Exec(WithOperationRequestID(bg, a), in)
	if err != nil {
		t.Fatal(err)
	}
	second, err := n.Exec(WithOperationRequestID(bg, b), in)
	if err != nil {
		t.Fatal(err)
	}
	if first["job_id"] != second["job_id"] || second["origin_request_id"] != a || second["operation_id"] != "exec-once" {
		t.Fatalf("retry changed identity: %#v", second)
	}
	r, err := n.Context(bg, ContextInput{Query: "operation:exec-once"})
	if err != nil {
		t.Fatal(err)
	}
	op := r["selected_operation"].(Result)
	if op["intent_state"] != "done" || op["outcome_status"] != "failed" || op["origin_request_id"] != a {
		t.Fatalf("intent confused with execution: %#v", op)
	}
}

func TestReceiptLegacyJobAndStaleHeartbeat(t *testing.T) {
	n := testNode(t)
	w := openWork(t, n, filepath.Join(n.Root, "p"), "open")
	j := seedRecoveryJob(t, n, w, "job_legacy", "running", "old output", 1)
	seedReceipt(t, n, w, "old-exec", "exec", "done", encodeOutcome(Result{"job_id": j.ID}, nil), 1)
	if _, err := n.DB.Exec("UPDATE jobs SET heartbeat=? WHERE id=?", now()-20000, j.ID); err != nil {
		t.Fatal(err)
	}
	r, err := n.ReadJob(bg, JobReadInput{WorkID: w.ID, JobID: j.ID})
	if err != nil {
		t.Fatal(err)
	}
	if r["operation_id"] != "old-exec" || r["origin_trace_available"] != false || r["state"] != "unknown" {
		t.Fatalf("bad legacy evidence: %#v", r)
	}
	op, err := n.operationReceipt(bg, "old-exec")
	if err != nil {
		t.Fatal(err)
	}
	if op["outcome_status"] != "unknown" {
		t.Fatal("stale heartbeat promoted to success")
	}
}

func TestReceiptAdditiveStoreUpgradePreservesIdentity(t *testing.T) {
	n := testNode(t)
	w := openWork(t, n, filepath.Join(n.Root, "p"), "open")
	put(t, n, w, "legacy-write", "old.txt", "keep")
	instance := n.InstanceID
	for _, q := range []string{"DROP TABLE operation_traces", "DROP INDEX operations_by_work", "DROP INDEX operations_by_job"} {
		if _, err := n.DB.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	upgraded, err := Open(Config{StateDir: n.StateDir})
	if err != nil {
		t.Fatal(err)
	}
	defer upgraded.Close()
	r, err := upgraded.Context(context.Background(), ContextInput{Query: "operation:legacy-write"})
	if err != nil {
		t.Fatal(err)
	}
	if upgraded.InstanceID != instance || r["work"].(Work).ID != w.ID || r["selected_operation"].(Result)["origin_trace_available"] != false {
		t.Fatal("upgrade lost legacy identity or invented tracing")
	}
}
