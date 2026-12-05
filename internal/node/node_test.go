package node

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

var bg = context.Background()

func testNode(t *testing.T) *Node {
	t.Helper()
	root := t.TempDir()
	n, e := Open(Config{StateDir: filepath.Join(root, "state"), NodeID: "test-node", Root: root, Executable: "/nonexistent/webcode"})
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { n.Close() })
	return n
}
func openWork(t *testing.T, n *Node, path, op string) Work {
	t.Helper()
	if e := os.MkdirAll(path, 0755); e != nil {
		t.Fatal(e)
	}
	r, e := n.OpenWork(bg, OpenInput{Path: path, Goal: "test development", OperationID: op})
	if e != nil {
		t.Fatal(e)
	}
	return r["work"].(Work)
}
func code(t *testing.T, e error, want string) {
	t.Helper()
	var f *Fault
	if !errors.As(e, &f) || f.Code != want {
		t.Fatalf("wanted %s, got %v", want, e)
	}
}
func put(t *testing.T, n *Node, w Work, op, path, text string) Result {
	t.Helper()
	r, e := n.Write(bg, WriteInput{WorkID: w.ID, OperationID: op, Path: path, Content: text})
	if e != nil {
		t.Fatal(e)
	}
	return r
}

func TestWorkspaceIdentityAndRecovery(t *testing.T) {
	n := testNode(t)
	w := openWork(t, n, filepath.Join(n.Root, "project"), "open-1")
	r, e := n.OpenWork(bg, OpenInput{Path: w.Path, Goal: w.Goal, OperationID: "open-1"})
	if e != nil {
		t.Fatal(e)
	}
	if r["work"].(Work).ID != w.ID {
		t.Fatal("retry created a second work")
	}
	_, e = n.OpenWork(bg, OpenInput{WorkID: w.ID, Path: filepath.Join(n.Root, "other")})
	code(t, e, "invalid_arguments")
	_, e = n.OpenWork(bg, OpenInput{Path: w.Path, Goal: "different", OperationID: "open-1"})
	code(t, e, "operation_conflict")
	_, e = n.Checkpoint(bg, CheckpointInput{WorkID: w.ID, OperationID: "cp-1", Summary: "test ran", NextStep: "verify again", Evidence: []string{"file.go"}})
	if e != nil {
		t.Fatal(e)
	}
	if e = n.Close(); e != nil {
		t.Fatal(e)
	}
	reopened, e := Open(Config{StateDir: n.StateDir})
	if e != nil {
		t.Fatal(e)
	}
	defer reopened.Close()
	resume, e := reopened.OpenWork(bg, OpenInput{WorkID: w.ID})
	if e != nil {
		t.Fatal(e)
	}
	if resume["work"].(Work).Path != w.Path {
		t.Fatal("wrong resumed path")
	}
	if len(resume["checkpoints"].([]Result)) != 1 {
		t.Fatal("checkpoint lost")
	}
	ctx, e := reopened.Context(bg, ContextInput{Query: "project"})
	if e != nil {
		t.Fatal(e)
	}
	if len(ctx["works"].([]Work)) != 1 {
		t.Fatalf("context: %#v", ctx)
	}
}
func TestExplicitWorkspacesNeverShareCwd(t *testing.T) {
	n := testNode(t)
	a := openWork(t, n, filepath.Join(n.Root, "a"), "oa")
	b := openWork(t, n, filepath.Join(n.Root, "b"), "ob")
	put(t, n, a, "wa", "name.txt", "A")
	put(t, n, b, "wb", "name.txt", "B")
	for _, tc := range []struct {
		w    Work
		want string
	}{{a, "A"}, {b, "B"}} {
		r, e := n.Read(bg, ReadInput{WorkID: tc.w.ID, Path: "name.txt"})
		if e != nil || r["content"] != tc.want {
			t.Fatalf("wrong workspace: %#v %v", r, e)
		}
	}
	_, e := n.Read(bg, ReadInput{Path: "name.txt"})
	code(t, e, "work_not_found")
}
func TestFilePreconditionsAndReplay(t *testing.T) {
	n := testNode(t)
	w := openWork(t, n, filepath.Join(n.Root, "project"), "open")
	created := put(t, n, w, "write", "sub/file.txt", "bad bad\n")
	sha := created["sha256"].(string)
	_, e := n.Write(bg, WriteInput{WorkID: w.ID, OperationID: "overwrite", Path: "sub/file.txt", Content: "overwritten"})
	code(t, e, "version_conflict")
	_, e = n.Edit(bg, EditInput{WorkID: w.ID, OperationID: "wrong-hash", Path: "sub/file.txt", ExpectedSHA: "stale", Old: "bad", New: "good", ExpectedMatches: 2})
	code(t, e, "version_conflict")
	_, e = n.Edit(bg, EditInput{WorkID: w.ID, OperationID: "wrong-count", Path: "sub/file.txt", ExpectedSHA: sha, Old: "bad", New: "good"})
	code(t, e, "match_conflict")
	in := EditInput{WorkID: w.ID, OperationID: "edit", Path: "sub/file.txt", ExpectedSHA: sha, Old: "bad", New: "good", ExpectedMatches: 2}
	r, e := n.Edit(bg, in)
	if e != nil {
		t.Fatal(e)
	}
	repeat, e := n.Edit(bg, in)
	if e != nil {
		t.Fatal(e)
	}
	if r["sha256"] != repeat["sha256"] {
		t.Fatal("replay changed result")
	}
	in.New = "other"
	_, e = n.Edit(bg, in)
	code(t, e, "operation_conflict")
	actual, e := os.ReadFile(filepath.Join(w.Path, "sub/file.txt"))
	if e != nil || string(actual) != "good good\n" {
		t.Fatalf("unexpected file %q %v", actual, e)
	}
	if e = os.WriteFile(filepath.Join(w.Path, "sub/file.txt"), []byte("manual edit"), 0644); e != nil {
		t.Fatal(e)
	}
	_, e = n.Edit(bg, EditInput{WorkID: w.ID, OperationID: "after-manual", Path: "sub/file.txt", ExpectedSHA: r["sha256"].(string), Old: "good", New: "other", ExpectedMatches: 2})
	code(t, e, "version_conflict")
	actual, _ = os.ReadFile(filepath.Join(w.Path, "sub/file.txt"))
	if string(actual) != "manual edit" {
		t.Fatal("manual edit overwritten")
	}
}
func TestReadPaginationAndRules(t *testing.T) {
	n := testNode(t)
	w := openWork(t, n, filepath.Join(n.Root, "project"), "open")
	put(t, n, w, "rules1", "AGENTS.md", "Root rule\n")
	put(t, n, w, "rules2", "sub/AGENTS.md", "Sub rule\n")
	put(t, n, w, "text", "sub/a.txt", "one\n二\nthree\n")
	r, e := n.Read(bg, ReadInput{WorkID: w.ID, Path: "sub/a.txt", MaxLines: 2})
	if e != nil {
		t.Fatal(e)
	}
	if r["content"] != "one\n二\n" || r["next_line"] != 3 || len(r["rules"].([]Result)) != 2 {
		t.Fatalf("bad read %#v", r)
	}
	next, e := n.Read(bg, ReadInput{WorkID: w.ID, Path: "sub/a.txt", StartLine: 3})
	if e != nil || next["content"] != "three\n" || next["truncated"] != false {
		t.Fatalf("next: %#v %v", next, e)
	}
	put(t, n, w, "long", "long.txt", strings.Repeat("x", 100))
	_, e = n.Read(bg, ReadInput{WorkID: w.ID, Path: "long.txt", MaxBytes: 10})
	code(t, e, "line_too_long")
}
func TestFilePathBoundaries(t *testing.T) {
	n := testNode(t)
	w := openWork(t, n, filepath.Join(n.Root, "project"), "open")
	outside := filepath.Join(n.Root, "outside")
	if e := os.Mkdir(outside, 0755); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(outside, "file"), []byte("outside"), 0644); e != nil {
		t.Fatal(e)
	}
	_, e := n.Read(bg, ReadInput{WorkID: w.ID, Path: "../outside/file"})
	code(t, e, "path_outside_workspace")
	if e = os.Symlink(outside, filepath.Join(w.Path, "link")); e == nil {
		_, e = n.Write(bg, WriteInput{WorkID: w.ID, OperationID: "through-link", Path: "link/new", Content: "no"})
		code(t, e, "path_outside_workspace")
	}
	_, e = n.OpenWork(bg, OpenInput{Path: "relative", OperationID: "relative"})
	code(t, e, "invalid_path")
}
func TestSearchBoundsAndHiddenFiles(t *testing.T) {
	n := testNode(t)
	w := openWork(t, n, filepath.Join(n.Root, "project"), "open")
	put(t, n, w, "text", "a.txt", "needle\nneedle\nneedle\n")
	put(t, n, w, "hidden", ".hidden", "needle\n")
	put(t, n, w, "deps", "node_modules/a", "needle\n")
	r, e := n.Search(bg, SearchInput{WorkID: w.ID, Query: "needle", Limit: 2})
	if e != nil {
		t.Fatal(e)
	}
	if len(r["matches"].([]Result)) != 2 || r["truncated"] != true {
		t.Fatalf("not bounded %#v", r)
	}
	r, e = n.Search(bg, SearchInput{WorkID: w.ID, Query: "needle", IncludeHidden: true})
	if e != nil {
		t.Fatal(e)
	}
	if len(r["matches"].([]Result)) != 4 {
		t.Fatalf("unexpected results %#v", r)
	}
	_, e = n.Search(bg, SearchInput{WorkID: w.ID, Query: "[", Regex: true})
	code(t, e, "invalid_regex")
}
func TestWorkspaceLeaseBlocksOtherWriters(t *testing.T) {
	n := testNode(t)
	a := openWork(t, n, filepath.Join(n.Root, "p"), "oa")
	b := openWork(t, n, a.Path, "ob")
	if _, e := n.DB.Exec("INSERT INTO leases(workspace_id,owner,kind) VALUES(?,'job_test','exec')", a.WorkspaceID); e != nil {
		t.Fatal(e)
	}
	_, e := n.Write(bg, WriteInput{WorkID: b.ID, OperationID: "write", Path: "x", Content: "x"})
	code(t, e, "workspace_busy")
	if _, e = n.DB.Exec("DELETE FROM leases WHERE owner='job_test'"); e != nil {
		t.Fatal(e)
	}
	put(t, n, b, "write", "x", "x")
}
func TestUnfinishedMutationIsNotReplayed(t *testing.T) {
	n := testNode(t)
	w := openWork(t, n, filepath.Join(n.Root, "p"), "open")
	in := WriteInput{WorkID: w.ID, OperationID: "uncertain", Path: "x", Content: "x"}
	fp := fingerprint([]any{w.ID, "write", in})
	if _, e := n.DB.Exec("INSERT INTO operations(id,work_id,kind,fingerprint,state,created) VALUES(?,?,'write',?,'pending',?)", in.OperationID, w.ID, fp, now()); e != nil {
		t.Fatal(e)
	}
	_, e := n.Write(bg, in)
	code(t, e, "outcome_unknown")
	if _, e = os.Stat(filepath.Join(w.Path, "x")); !os.IsNotExist(e) {
		t.Fatal("uncertain operation was replayed")
	}
}
func TestStaleRunnerRemainsUnknownAndLocked(t *testing.T) {
	n := testNode(t)
	w := openWork(t, n, filepath.Join(n.Root, "p"), "open")
	old := now() - 20000
	_, e := n.DB.Exec("INSERT INTO jobs(id,work_id,command,cwd,shell,timeout_ms,interactive,state,created,heartbeat) VALUES('job_stale',?,'sleep 1',?,'sh',1000,0,'running',?,?)", w.ID, w.Path, old, old)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = n.DB.Exec("INSERT INTO leases(workspace_id,owner,kind) VALUES(?,'job_stale','exec')", w.WorkspaceID); e != nil {
		t.Fatal(e)
	}
	r, e := n.ReadJob(bg, JobReadInput{WorkID: w.ID, JobID: "job_stale"})
	if e != nil {
		t.Fatal(e)
	}
	if r["state"] != "unknown" || r["successful"] != false {
		t.Fatalf("false success %#v", r)
	}
	var leases int
	if e = n.DB.QueryRow("SELECT COUNT(*) FROM leases").Scan(&leases); e != nil || leases != 1 {
		t.Fatal("read released uncertain lease")
	}
	_, e = n.ReadJob(bg, JobReadInput{WorkID: "wrong", JobID: "job_stale"})
	code(t, e, "job_not_found")
}
func TestRunnerStartFailureIsNotRetried(t *testing.T) {
	n := testNode(t)
	w := openWork(t, n, filepath.Join(n.Root, "p"), "open")
	in := ExecInput{WorkID: w.ID, OperationID: "run", Command: "echo test"}
	r, e := n.Exec(bg, in)
	if e != nil {
		t.Fatal(e)
	}
	if r["state"] != "failed" {
		t.Fatalf("wanted launch failure %#v", r)
	}
	again, e := n.Exec(bg, in)
	if e != nil || r["job_id"] != again["job_id"] {
		t.Fatalf("duplicate launch %#v %v", again, e)
	}
	var total int
	n.DB.QueryRow("SELECT COUNT(*) FROM jobs").Scan(&total)
	if total != 1 {
		t.Fatalf("jobs=%d", total)
	}
}
func TestCappedLogPreservesPrefixAndCountsDroppedBytes(t *testing.T) {
	f, e := os.CreateTemp(t.TempDir(), "log")
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	l := &cappedLog{file: f, written: maxJobLogBytes - 4}
	count, e := l.Write([]byte("0123456789"))
	if e != nil || count != 10 {
		t.Fatal(count, e)
	}
	dropped, e := l.snapshot()
	if e != nil || dropped != 6 {
		t.Fatal(dropped, e)
	}
	b, _ := os.ReadFile(f.Name())
	if string(b) != "0123" {
		t.Fatalf("prefix=%q", b)
	}
}
func TestCheckpointRetryDoesNotDuplicate(t *testing.T) {
	n := testNode(t)
	w := openWork(t, n, filepath.Join(n.Root, "p"), "open")
	in := CheckpointInput{WorkID: w.ID, OperationID: "cp", Summary: "observed", NextStep: "next"}
	a, e := n.Checkpoint(bg, in)
	if e != nil {
		t.Fatal(e)
	}
	b, e := n.Checkpoint(bg, in)
	if e != nil || !reflect.DeepEqual(a, b) {
		t.Fatalf("replay mismatch %#v %#v %v", a, b, e)
	}
	var count int
	n.DB.QueryRow("SELECT COUNT(*) FROM checkpoints").Scan(&count)
	if count != 1 {
		t.Fatal(count)
	}
}
