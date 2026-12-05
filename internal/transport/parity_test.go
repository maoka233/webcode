package transport

import (
	"strings"
	"testing"
)

// Exercise the whole model-facing coding loop through real MCP requests and
// detached native runners, not a mock of the backend functions.
func TestCodingLoopFailureResumeEditRetestAndReplay(t *testing.T) {
	unixOnly(t)
	f := setup(t)
	w := newWork(t, f, "coding-open")
	call(t, f.session, "write", map[string]any{"work_id": w, "operation_id": "coding-write", "path": "verify.sh", "content": "#!/bin/sh\nprintf 'FIXTURE_FAILURE\\n' >&2\nexit 9\n"})
	failed := call(t, f.session, "exec", map[string]any{"work_id": w, "operation_id": "coding-fail", "command": "sh verify.sh", "wait_ms": 5000})
	if failed["state"] != "failed" || failed["exit_code"] != float64(9) || !strings.Contains(failed["output"].(string), "FIXTURE_FAILURE") {
		t.Fatalf("failure not returned in one call: %#v", failed)
	}
	f.session.Close()
	s := connect(t, f.http.URL+"/mcp")
	resume := call(t, s, "workspace_open", map[string]any{"work_id": w})
	recovery := resume["recovery"].(map[string]any)
	latest := recovery["latest_finished_job"].(map[string]any)
	if latest["job_id"] != failed["job_id"] || latest["successful"] != false || !strings.Contains(latest["output"].(string), "FIXTURE_FAILURE") {
		t.Fatalf("resume lost actual failure: %#v", recovery)
	}
	file := call(t, s, "read", map[string]any{"work_id": w, "path": "verify.sh"})
	call(t, s, "edit", map[string]any{"work_id": w, "operation_id": "coding-fix", "path": "verify.sh", "expected_sha256": file["sha256"], "old": "printf 'FIXTURE_FAILURE\\n' >&2\nexit 9", "new": "printf 'FIXTURE_PASS\\n'\nexit 0"})
	passed := call(t, s, "exec", map[string]any{"work_id": w, "operation_id": "coding-pass", "command": "sh verify.sh", "wait_ms": 5000})
	if passed["successful"] != true || passed["exit_code"] != float64(0) || passed["next_action"] != nil {
		t.Fatalf("fixed test not completed: %#v", passed)
	}
	replay := call(t, s, "exec", map[string]any{"work_id": w, "operation_id": "coding-pass", "command": "sh verify.sh", "wait_ms": 1})
	if replay["job_id"] != passed["job_id"] {
		t.Fatal("response wait changed command identity / launched duplicate")
	}
	resume = call(t, s, "workspace_open", map[string]any{"work_id": w})
	latest = resume["recovery"].(map[string]any)["latest_finished_job"].(map[string]any)
	if latest["job_id"] != passed["job_id"] || latest["successful"] != true {
		t.Fatalf("resume retained stale failure: %#v", latest)
	}
}

func TestForegroundCoalescesInitialOutputAndLongJobSuppliesCursor(t *testing.T) {
	unixOnly(t)
	f := setup(t)
	w := newWork(t, f, "foreground-open")
	r := call(t, f.session, "exec", map[string]any{"work_id": w, "operation_id": "foreground", "command": "printf 'FIRST\\n'; sleep 0.15; printf 'LAST\\n'", "wait_ms": 5000})
	if r["successful"] != true || r["output"] != "FIRST\nLAST\n" {
		t.Fatalf("returned too early: %#v", r)
	}
	r = call(t, f.session, "exec", map[string]any{"work_id": w, "operation_id": "long-command", "command": "printf 'READY\\n'; sleep 0.4; printf 'DONE\\n'", "wait_ms": 1, "timeout_ms": 10000})
	if r["successful"] == true {
		t.Fatal("long command unexpectedly completed before the response budget")
	}
	action, ok := r["next_action"].(map[string]any)
	if !ok || action["tool"] != "job_read" {
		t.Fatalf("missing continuation: %#v", r)
	}
	args := action["arguments"].(map[string]any)
	if args["work_id"] != w || args["job_id"] != r["job_id"] {
		t.Fatalf("wrong continuation identity: %#v", args)
	}
	// Zero cursors are omitted in the JSON arguments; they must remain valid.
	if r["next_cursor"] != float64(0) && args["cursor"] != r["next_cursor"] {
		t.Fatal("continuation did not use returned byte offset")
	}
	finished := await(t, f.session, w, r["job_id"].(string))
	if finished["successful"] != true || !strings.Contains(finished["output"].(string), "DONE") {
		t.Fatalf("long job failed: %#v", finished)
	}
}
