package transport

import (
	"context"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFlowBatchMCPAndLegacySingleEdit(t *testing.T) {
	f := setup(t)
	w := newWork(t, f, "batch-open")
	for _, p := range []string{"a.txt", "b.txt"} {
		call(t, f.session, "write", map[string]any{"work_id": w, "operation_id": "create-" + p, "path": p, "content": "first second"})
	}
	r := call(t, f.session, "read", map[string]any{"work_id": w, "files": []any{map[string]any{"path": "a.txt"}, map[string]any{"path": "b.txt"}}})
	files := []any{}
	for i, p := range []string{"a.txt", "b.txt"} {
		v := r["files"].([]any)[i].(map[string]any)
		files = append(files, map[string]any{"path": p, "expected_sha256": v["sha256"], "edits": []any{map[string]any{"old": "first", "new": "1"}, map[string]any{"old": "second", "new": "2"}}})
	}
	args := map[string]any{"work_id": w, "operation_id": "batch-patch", "files": files}
	edited := call(t, f.session, "edit", args)
	if edited["state"] != "applied" || edited["applied_count"] != float64(2) {
		t.Fatal(edited)
	}
	call(t, f.session, "edit", args)
	r = call(t, f.session, "read", map[string]any{"work_id": w, "path": "a.txt"})
	if r["content"] != "1 2" {
		t.Fatal(r)
	}
	call(t, f.session, "edit", map[string]any{"work_id": w, "operation_id": "legacy-delete", "path": "a.txt", "expected_sha256": r["sha256"], "old": "1 ", "new": ""})
	r = call(t, f.session, "read", map[string]any{"work_id": w, "path": "a.txt"})
	if r["content"] != "2" {
		t.Fatal(r)
	}
}
func TestFlowBusyWriteWaitsAndRequestCancellationDoesNotWrite(t *testing.T) {
	unixOnly(t)
	f := setup(t)
	w := newWork(t, f, "wait-open")
	r := call(t, f.session, "exec", map[string]any{"work_id": w, "operation_id": "holder", "command": "sleep 0.25; printf done", "wait_ms": 1, "lease_wait_ms": 0})
	if r["state"] == "succeeded" {
		t.Fatal("fixture finished before wait")
	}
	result := call(t, f.session, "write", map[string]any{"work_id": w, "operation_id": "write-after", "path": "after", "content": "ok", "lease_wait_ms": 2000})
	if result["lease_waited_ms"] == nil {
		t.Fatal("no admission wait", result)
	}
	r = call(t, f.session, "exec", map[string]any{"work_id": w, "operation_id": "holder-input", "command": "printf ready; IFS= read -r value || :", "interactive": true, "timeout_ms": 10000})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	_, err := f.session.CallTool(ctx, &mcp.CallToolParams{Name: "write", Arguments: map[string]any{"work_id": w, "operation_id": "cancel-wait", "path": "never", "content": "no", "lease_wait_ms": 5000}})
	cancel()
	if err == nil {
		t.Fatal("expected waiting request cancellation")
	}
	call(t, f.session, "job_input", map[string]any{"work_id": w, "job_id": r["job_id"], "operation_id": "holder-eof", "close_stdin": true})
	await(t, f.session, w, r["job_id"].(string))
	time.Sleep(100 * time.Millisecond)
	if _, err = os.Stat(filepath.Join(f.root, "project", "never")); !os.IsNotExist(err) {
		t.Fatal("cancelled HTTP admission wrote file", err)
	}
}
func TestFlowCompletionContinuationPreservesJobIdentity(t *testing.T) {
	unixOnly(t)
	f := setup(t)
	w := newWork(t, f, "completion-open")
	r := call(t, f.session, "exec", map[string]any{"work_id": w, "operation_id": "progress", "command": "printf first; sleep .25; printf last", "wait_ms": 1})
	next := r["next_action"].(map[string]any)["arguments"].(map[string]any)
	if next["wait_mode"] != "completion" {
		t.Fatal(next)
	}
	done := call(t, f.session, "job_read", next)
	if done["successful"] != true {
		t.Fatal(done)
	}
	again := call(t, f.session, "exec", map[string]any{"work_id": w, "operation_id": "progress", "command": "printf first; sleep .25; printf last", "wait_ms": 15000, "wait_mode": "data", "lease_wait_ms": 0})
	if again["job_id"] != r["job_id"] {
		t.Fatal("response options changed execution identity")
	}
}
