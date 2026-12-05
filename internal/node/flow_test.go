package node

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestFlowRulesAreCallerScopedAndChangedRulesReappear(t *testing.T) {
	n := testNode(t)
	w := openWork(t, n, filepath.Join(n.Root, "project"), "open")
	rule := filepath.Join(w.Path, "AGENTS.md")
	if err := os.WriteFile(rule, []byte("first rule"), 0600); err != nil {
		t.Fatal(err)
	}
	put(t, n, w, "file", "a.txt", "one\ntwo\n")
	first, err := n.Read(bg, ReadInput{WorkID: w.ID, Path: "a.txt"})
	if err != nil {
		t.Fatal(err)
	}
	r := first["rules"].([]Result)[0]
	known := map[string]string{rule: r["sha256"].(string)}
	second, err := n.Read(bg, ReadInput{WorkID: w.ID, Path: "a.txt", KnownRules: known})
	if err != nil {
		t.Fatal(err)
	}
	if second["rules"].([]Result)[0]["content"] != nil || second["rules"].([]Result)[0]["unchanged"] != true {
		t.Fatal(second)
	}
	again, _ := n.Read(bg, ReadInput{WorkID: w.ID, Path: "a.txt"})
	if again["rules"].([]Result)[0]["content"] != "first rule" {
		t.Fatal("new caller did not get rules")
	}
	if err = os.WriteFile(rule, []byte("changed rule"), 0600); err != nil {
		t.Fatal(err)
	}
	changed, _ := n.Read(bg, ReadInput{WorkID: w.ID, Path: "a.txt", KnownRules: known})
	if changed["rules"].([]Result)[0]["content"] != "changed rule" {
		t.Fatal("known hash hid changed rules")
	}
}
func TestFlowContextFiltersJobsAndFullHistoryRemainsAvailable(t *testing.T) {
	n := testNode(t)
	a := openWork(t, n, filepath.Join(n.Root, "alpha"), "a")
	b := openWork(t, n, filepath.Join(n.Root, "beta"), "b")
	for i := 0; i < 7; i++ {
		seedRecoveryJob(t, n, a, id("job_"), "succeeded", "old\n", int64(i+1))
	}
	seedRecoveryJob(t, n, b, "job_other", "failed", "unrelated", 100)
	seedRecoveryJob(t, n, a, "job_old_active", "running", "working", 1)
	for i := 0; i < 3; i++ {
		_, err := n.Checkpoint(bg, CheckpointInput{WorkID: a.ID, OperationID: id("cp_"), Summary: "summary", NextStep: "next"})
		if err != nil {
			t.Fatal(err)
		}
	}
	c, err := n.Context(bg, ContextInput{Query: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	jobs := c["recent_jobs"].([]Result)
	if len(jobs) != 3 || jobs[0]["job_id"] != "job_old_active" || c["recent_jobs_truncated"] != true {
		t.Fatal(c)
	}
	for _, j := range jobs {
		if j["work_id"] != a.ID {
			t.Fatal("unrelated history leaked into filtered result")
		}
	}
	compact, err := n.OpenWork(bg, OpenInput{WorkID: a.ID})
	if err != nil {
		t.Fatal(err)
	}
	full, err := n.OpenWork(bg, OpenInput{WorkID: a.ID, Detail: "full"})
	if err != nil {
		t.Fatal(err)
	}
	if compact["jobs"] != nil || len(compact["checkpoints"].([]Result)) != 1 || len(full["checkpoints"].([]Result)) != 3 || len(full["jobs"].([]Result)) != 8 {
		t.Fatal("history compact/full contract failed")
	}
	if len(compact["recovery"].(Result)["active_jobs"].([]Result)) != 1 {
		t.Fatal("compact dropped active job")
	}
}
func TestFlowBatchReadBudgetErrorsAndOneRuleSet(t *testing.T) {
	n := testNode(t)
	w := openWork(t, n, filepath.Join(n.Root, "project"), "open")
	put(t, n, w, "rules", "AGENTS.md", "hello")
	for _, p := range []string{"a", "b", "c"} {
		put(t, n, w, "write-"+p, p, strings.Repeat("a\n", 20))
	}
	r, err := n.Read(bg, ReadInput{WorkID: w.ID, Files: []ReadRange{{Path: "a"}, {Path: "b"}, {Path: "c"}}, MaxBytes: 50})
	if err != nil {
		t.Fatal(err)
	}
	if r["content_bytes"].(int) > 50 || r["next_index"] != 2 || len(r["rules"].([]Result)) != 1 {
		t.Fatal(r)
	}
	r, err = n.Read(bg, ReadInput{WorkID: w.ID, Files: []ReadRange{{Path: "missing"}, {Path: "a"}}})
	if err != nil {
		t.Fatal(err)
	}
	fs := r["files"].([]Result)
	if fs[0]["error"] == nil || fs[1]["sha256"] == nil || r["complete"] != false {
		t.Fatal(r)
	}
}
func TestFlowBatchEditPreflightAndReplay(t *testing.T) {
	n := testNode(t)
	w := openWork(t, n, filepath.Join(n.Root, "project"), "open")
	a := put(t, n, w, "a", "a", "alpha beta")
	b := put(t, n, w, "b", "b", "first second")
	in := EditInput{WorkID: w.ID, OperationID: "batch-bad", Files: []FilePatch{{Path: "a", ExpectedSHA: a["sha256"].(string), Edits: []TextEdit{{Old: "alpha", New: "A"}, {Old: "beta", New: "B"}}}, {Path: "b", ExpectedSHA: strings.Repeat("0", 64), Edits: []TextEdit{{Old: "first", New: "1"}}}}}
	_, err := n.Edit(bg, in)
	code(t, err, "version_conflict")
	actual, _ := os.ReadFile(filepath.Join(w.Path, "a"))
	if string(actual) != "alpha beta" {
		t.Fatal("first file changed before all prechecks passed")
	}
	in.OperationID = "batch-ok"
	in.Files[1].ExpectedSHA = b["sha256"].(string)
	r, err := n.Edit(bg, in)
	if err != nil || r["state"] != "applied" || r["applied_count"] != 2 {
		t.Fatal(r, err)
	}
	actual, _ = os.ReadFile(filepath.Join(w.Path, "a"))
	if string(actual) != "A B" {
		t.Fatal(string(actual))
	}
	zero := 0
	in.LeaseWaitMS = &zero
	replay, err := n.Edit(bg, in)
	if err != nil || replay["state"] != "applied" {
		t.Fatal("changed waiting budget changed operation identity", replay, err)
	}
	in.Files[0].Edits[0].New = "different"
	_, err = n.Edit(bg, in)
	code(t, err, "operation_conflict")
}
func TestFlowBatchLateFailureReportsAppliedFiles(t *testing.T) {
	files := []preparedFile{{path: "first", after: []byte("A")}, {path: "second", after: []byte("B")}, {path: "third", after: []byte("C")}}
	count := 0
	r := applyPrepared(files, func(p preparedFile) error {
		count++
		if p.path == "second" {
			return errors.New("simulated late external modification")
		}
		return nil
	})
	if count != 2 || r["applied_count"] != 1 || r["uncertain_path"] != "second" || r["state"] != "partial_or_unknown" || r["retry_safe"] != false || r["_tool_error"] != true {
		t.Fatal(r)
	}
}
func TestFlowLegacyDeletionFingerprintUnchanged(t *testing.T) {
	in := EditInput{WorkID: "w", OperationID: "op", Path: "p", ExpectedSHA: "sha", Old: "old", New: ""}
	expected := `{"work_id":"w","operation_id":"op","path":"p","expected_sha256":"sha","old":"old","new":""}`
	if marshal(legacyEdit(in)) != expected {
		t.Fatal(marshal(legacyEdit(in)))
	}
}
func TestFlowLeaseWaitCompletesWithoutReplayingEffects(t *testing.T) {
	var attempts atomic.Int32
	start := time.Now()
	r, err := withWorkspaceWait(bg, time.Second, func() (Result, error) {
		if attempts.Add(1) < 3 {
			return nil, &Fault{Code: "workspace_busy", Details: Result{"requested_operation_started": false}}
		}
		return Result{"state": "done"}, nil
	})
	if err != nil || r["state"] != "done" || attempts.Load() != 3 || time.Since(start) < 150*time.Millisecond || r["lease_waited_ms"] == nil {
		t.Fatal(r, err, attempts.Load())
	}
	attempts.Store(0)
	_, err = withWorkspaceWait(bg, time.Second, func() (Result, error) { attempts.Add(1); return nil, fail("outcome_unknown", "do not repeat") })
	if err == nil || attempts.Load() != 1 {
		t.Fatal("uncertain operation retried")
	}
}
func TestFlowLeaseCancellationCreatesNoIntent(t *testing.T) {
	n := testNode(t)
	w := openWork(t, n, filepath.Join(n.Root, "project"), "open")
	_, err := n.DB.Exec("INSERT INTO leases(workspace_id,owner,kind) VALUES(?,?,'exec')", w.WorkspaceID, "job_blocked")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(bg, 50*time.Millisecond)
	defer cancel()
	wait := 5000
	_, err = n.Write(ctx, WriteInput{WorkID: w.ID, OperationID: "cancelled-before-start", Path: "never", Content: "never", LeaseWaitMS: &wait})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	var count int
	err = n.DB.QueryRow("SELECT COUNT(*) FROM operations WHERE id='cancelled-before-start'").Scan(&count)
	if err != nil || count != 0 {
		t.Fatal("cancelled admission saved intent", count, err)
	}
	if _, err = os.Stat(filepath.Join(w.Path, "never")); !os.IsNotExist(err) {
		t.Fatal("file written after disconnected wait")
	}
}
func TestFlowCompletionWaitDataAndInteractiveModes(t *testing.T) {
	n := testNode(t)
	w := openWork(t, n, filepath.Join(n.Root, "project"), "open")
	seedRecoveryJob(t, n, w, "job_data", "running", "first\n", 1)
	start := time.Now()
	r, err := n.ReadJob(bg, JobReadInput{WorkID: w.ID, JobID: "job_data", WaitMS: 5000, WaitMode: "data"})
	if err != nil || time.Since(start) > time.Second || r["output"] != "first\n" {
		t.Fatal(r, err)
	}
	done := make(chan error, 1)
	go func() {
		time.Sleep(120 * time.Millisecond)
		exit := 0
		done <- n.finishJob("job_data", "succeeded", &exit, "", 0)
	}()
	r, err = n.ReadJob(bg, JobReadInput{WorkID: w.ID, JobID: "job_data", WaitMS: 2000})
	if e := <-done; e != nil {
		t.Fatal(e)
	}
	if err != nil || r["successful"] != true {
		t.Fatal(r, err)
	}
	seedRecoveryJob(t, n, w, "job_prompt", "running", "input?", 2)
	_, err = n.DB.Exec("UPDATE jobs SET interactive=1 WHERE id='job_prompt'")
	if err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	r, err = n.ReadJob(bg, JobReadInput{WorkID: w.ID, JobID: "job_prompt", WaitMS: 5000, WaitMode: "completion"})
	if err != nil || time.Since(start) > time.Second || r["state"] != "running" {
		t.Fatal("interactive prompt delayed", r, err)
	}
}
