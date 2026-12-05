package node

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func seedRecoveryJob(t *testing.T, n *Node, w Work, id, state, output string, created int64) Job {
	t.Helper()
	finished := int64(0)
	var exit any
	if terminal(state) {
		finished = created
		exit = 0
		if state != "succeeded" {
			exit = 9
		}
	}
	_, err := n.DB.Exec("INSERT INTO jobs(id,work_id,command,cwd,shell,timeout_ms,interactive,state,created,heartbeat,finished,exit_code) VALUES(?,?,?,?,?,10000,0,?,?,?,?,?)", id, w.ID, "test command", w.Path, defaultShell(), state, created, now(), finished, exit)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(n.jobDir(id), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(n.jobDir(id), "output.log"), []byte(output), 0600); err != nil {
		t.Fatal(err)
	}
	j, err := n.getJob(bg, w.ID, id)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func TestWorkRecoveryKeepsOldActiveJobsAndExplicitRelatedWorks(t *testing.T) {
	n := testNode(t)
	w := openWork(t, n, filepath.Join(n.Root, "project"), "open")
	other := openWork(t, n, w.Path, "other-task")
	_ = openWork(t, n, filepath.Join(n.Root, "unrelated"), "unrelated")
	seedRecoveryJob(t, n, w, "job_active", "running", "still working\n", 1)
	for i := 0; i < 25; i++ {
		seedRecoveryJob(t, n, w, fmt.Sprintf("job_done_%d", i), "succeeded", "done\n", int64(i+2))
	}
	seedRecoveryJob(t, n, w, "job_failure", "failed", strings.Repeat("二", 2000)+"\nFAILED: verify this\n", 100)
	r, err := n.Baseline(bg, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	recovery := r["recovery"].(Result)
	active := recovery["active_jobs"].([]Result)
	if len(active) != 1 || active[0]["job_id"] != "job_active" {
		t.Fatalf("active job lost: %#v", recovery)
	}
	action := active[0]["next_action"].(Result)
	args := action["arguments"].(JobReadInput)
	if args.WorkID != w.ID || args.JobID != "job_active" || args.Cursor != int64(len("still working\n")) {
		t.Fatalf("wrong continuation: %#v", action)
	}
	latest := recovery["latest_finished_job"].(Result)
	if latest["successful"] != false || latest["state"] != "failed" || latest["earlier_output_available"] != true {
		t.Fatalf("failure hidden: %#v", latest)
	}
	output := latest["output"].(string)
	if len(output) > 4099 || !utf8.ValidString(output) || strings.Contains(output, "�") || !strings.HasSuffix(output, "FAILED: verify this\n") {
		t.Fatalf("bad tail: %q", output)
	}
	related := recovery["related_works"].([]Work)
	if len(related) != 1 || related[0].ID != other.ID {
		t.Fatalf("wrong related works: %#v", related)
	}
	again, err := n.Baseline(bg, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	if again["recovery"].(Result)["latest_finished_job"].(Result)["cursor"] != latest["cursor"] {
		t.Fatal("baseline consumed another reader's cursor")
	}
}

func TestWorkRecoveryBoundsAndUnknownState(t *testing.T) {
	n := testNode(t)
	w := openWork(t, n, filepath.Join(n.Root, "project"), "open")
	for i := 0; i < 12; i++ {
		seedRecoveryJob(t, n, w, fmt.Sprintf("job_active_%d", i), "running", "waiting", int64(i))
	}
	if _, err := n.DB.Exec("UPDATE jobs SET heartbeat=?", now()-20000); err != nil {
		t.Fatal(err)
	}
	r, err := n.workRecovery(bg, w)
	if err != nil {
		t.Fatal(err)
	}
	if r["active_jobs_truncated"] != true || len(r["active_jobs"].([]Result)) != 10 {
		t.Fatalf("unbounded result: %#v", r)
	}
	for _, j := range r["active_jobs"].([]Result) {
		if j["state"] != "unknown" || j["successful"] != false || j["next_action"] == nil {
			t.Fatalf("unknown treated as completed: %#v", j)
		}
	}
}

func TestCompletionWaitCoalescesButReadJobReturnsFirstData(t *testing.T) {
	n := testNode(t)
	w := openWork(t, n, filepath.Join(n.Root, "project"), "open")
	seedRecoveryJob(t, n, w, "job_wait", "running", "FIRST\n", 1)
	first, err := n.ReadJob(bg, JobReadInput{WorkID: w.ID, JobID: "job_wait", WaitMS: 5000})
	if err != nil || first["state"] != "running" {
		t.Fatalf("read did not return first data: %#v %v", first, err)
	}
	done := make(chan error, 1)
	go func() {
		time.Sleep(100 * time.Millisecond)
		f, err := os.OpenFile(filepath.Join(n.jobDir("job_wait"), "output.log"), os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			done <- err
			return
		}
		_, err = f.WriteString("SECOND\n")
		f.Close()
		if err == nil {
			exit := 0
			err = n.finishJob("job_wait", "succeeded", &exit, "", 0)
		}
		done <- err
	}()
	r, err := n.readJob(bg, JobReadInput{WorkID: w.ID, JobID: "job_wait", WaitMS: 2000}, true)
	if finishErr := <-done; finishErr != nil {
		t.Fatal(finishErr)
	}
	if err != nil || r["successful"] != true || r["output"] != "FIRST\nSECOND\n" || r["next_action"] != nil {
		t.Fatalf("coalescing failed: %#v %v", r, err)
	}
}

func TestCompletionWaitBudgetCancellationAndLogCap(t *testing.T) {
	n := testNode(t)
	w := openWork(t, n, filepath.Join(n.Root, "project"), "open")
	seedRecoveryJob(t, n, w, "job_wait", "running", "pending", 1)
	r, err := n.readJob(bg, JobReadInput{WorkID: w.ID, JobID: "job_wait", WaitMS: 30}, true)
	if err != nil || r["state"] != "running" || r["next_action"] == nil {
		t.Fatalf("budget failed: %#v %v", r, err)
	}
	ctx, cancel := context.WithCancel(bg)
	cancel()
	_, err = n.readJob(ctx, JobReadInput{WorkID: w.ID, JobID: "job_wait", WaitMS: 5000}, true)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation ignored: %v", err)
	}
	j, err := n.getJob(bg, w.ID, "job_wait")
	if err != nil || j.State != "running" {
		t.Fatal("request cancellation altered persistent job")
	}
	seedRecoveryJob(t, n, w, "job_large", "running", strings.Repeat("x", 66000), 2)
	r, err = n.readJob(bg, JobReadInput{WorkID: w.ID, JobID: "job_large", WaitMS: 5000}, true)
	if err != nil || r["has_more"] != true || len(r["output"].(string)) != 65536 {
		t.Fatalf("large log unbounded: %#v %v", r, err)
	}
}

func TestBusyFaultIncludesBlockingWorkAndNeverStartsRequestedOperation(t *testing.T) {
	n := testNode(t)
	a := openWork(t, n, filepath.Join(n.Root, "project"), "a")
	b := openWork(t, n, a.Path, "b")
	seedRecoveryJob(t, n, a, "job_blocker", "running", "testing", 1)
	if _, err := n.DB.Exec("INSERT INTO leases(workspace_id,owner,kind) VALUES(?,?,'exec')", a.WorkspaceID, "job_blocker"); err != nil {
		t.Fatal(err)
	}
	_, err := n.Exec(bg, ExecInput{WorkID: b.ID, OperationID: "blocked", Command: "echo never"})
	var f *Fault
	if !errors.As(err, &f) || f.Code != "workspace_busy" || f.Details["requested_operation_started"] != false {
		t.Fatalf("wrong busy fault: %v", err)
	}
	args := f.Details["next_action"].(Result)["arguments"].(JobReadInput)
	if args.WorkID != a.ID || args.JobID != "job_blocker" {
		t.Fatalf("wrong blocker: %#v", args)
	}
	var count int
	if err = n.DB.QueryRow("SELECT COUNT(*) FROM operations WHERE id='blocked'").Scan(&count); err != nil || count != 0 {
		t.Fatal("busy operation was persisted/launched")
	}
}

func TestRuntimeBuildCopiesResultAndGitFailureIsExplicit(t *testing.T) {
	one := RuntimeBuild()
	if one["source"] != "running_process" || len(one["executable_sha256"].(string)) != 64 {
		t.Fatalf("missing build identity: %#v", one)
	}
	one["version"] = "wrong"
	if RuntimeBuild()["version"] != Version {
		t.Fatal("caller corrupted build cache")
	}
	git := gitBaseline(bg, t.TempDir())
	root := git["root"].(Result)
	if root["ok"] != false || root["error"] == nil {
		t.Fatalf("git error hidden: %#v", git)
	}
}
