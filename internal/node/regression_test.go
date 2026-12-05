package node

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParentAndChildWorkspaceLeasesConflict(t *testing.T) {
	n := testNode(t)
	parent := openWork(t, n, filepath.Join(n.Root, "project"), "parent")
	child := openWork(t, n, filepath.Join(parent.Path, "sub"), "child")
	if _, e := n.DB.Exec("INSERT INTO leases(workspace_id,owner,kind) VALUES(?,'parent-job','exec')", parent.WorkspaceID); e != nil {
		t.Fatal(e)
	}
	_, e := n.Write(bg, WriteInput{WorkID: child.ID, OperationID: "write-child", Path: "x", Content: "x"})
	code(t, e, "workspace_busy")
	if _, e = n.DB.Exec("DELETE FROM leases WHERE owner='parent-job'"); e != nil {
		t.Fatal(e)
	}
	if _, e = n.DB.Exec("INSERT INTO leases(workspace_id,owner,kind) VALUES(?,'child-job','exec')", child.WorkspaceID); e != nil {
		t.Fatal(e)
	}
	_, e = n.Write(bg, WriteInput{WorkID: parent.ID, OperationID: "write-parent", Path: "sub/x", Content: "x"})
	code(t, e, "workspace_busy")
}
func TestTinyLogPagesPreserveUnicode(t *testing.T) {
	n := testNode(t)
	w := openWork(t, n, filepath.Join(n.Root, "project"), "open")
	text := "中文🙂\nrepeat\nrepeat\n"
	j := "job_unicode"
	stamp := now()
	_, e := n.DB.Exec("INSERT INTO jobs(id,work_id,command,cwd,shell,timeout_ms,interactive,state,exit_code,created,heartbeat) VALUES(?,?,'true',?,'sh',1000,0,'succeeded',0,?,?)", j, w.ID, w.Path, stamp, stamp)
	if e != nil {
		t.Fatal(e)
	}
	if e = os.MkdirAll(n.jobDir(j), 0700); e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(filepath.Join(n.jobDir(j), "output.log"), []byte(text), 0600); e != nil {
		t.Fatal(e)
	}
	var got strings.Builder
	cursor := int64(0)
	for i := 0; i < 100; i++ {
		r, e := n.ReadJob(bg, JobReadInput{WorkID: w.ID, JobID: j, Cursor: cursor, MaxBytes: 1})
		if e != nil {
			t.Fatal(e)
		}
		got.WriteString(r["output"].(string))
		next := r["next_cursor"].(int64)
		if next < cursor {
			t.Fatal("cursor moved backward")
		}
		cursor = next
		if r["has_more"] == false {
			break
		}
	}
	if got.String() != text {
		t.Fatalf("unicode or repeated lines corrupted: %q", got.String())
	}
	// A second reader starting at zero gets the complete log, not a global read cursor.
	r, e := n.ReadJob(bg, JobReadInput{WorkID: w.ID, JobID: j})
	if e != nil || r["output"] != text {
		t.Fatalf("reader interference: %#v %v", r, e)
	}
}
func TestStateIdentityAndSchemaMismatchAreRejected(t *testing.T) {
	n := testNode(t)
	other, e := Open(Config{StateDir: n.StateDir, NodeID: "wrong-node"})
	if e == nil {
		other.Close()
		t.Fatal("node identity was silently replaced")
	}
	if _, e = n.DB.Exec("UPDATE meta SET value='999' WHERE key='schema_version'"); e != nil {
		t.Fatal(e)
	}
	other, e = Open(Config{StateDir: n.StateDir})
	if e == nil {
		other.Close()
		t.Fatal("future schema silently accepted")
	}
	if _, e = n.DB.Exec("UPDATE meta SET value='1' WHERE key='schema_version'"); e != nil {
		t.Fatal(e)
	}
}
func TestManyShortLinesUseBoundedOutput(t *testing.T) {
	n := testNode(t)
	w := openWork(t, n, filepath.Join(n.Root, "project"), "open")
	put(t, n, w, "newlines", "lines.txt", strings.Repeat("\n", 1<<20))
	r, e := n.Read(bg, ReadInput{WorkID: w.ID, Path: "lines.txt", MaxLines: 2})
	if e != nil {
		t.Fatal(e)
	}
	if r["content"] != "\n\n" || r["total_lines"] != 1<<20 || r["next_line"] != 3 {
		t.Fatalf("bad bounded read %#v", r)
	}
}
func TestLargeRulesAreExplicitlyTruncated(t *testing.T) {
	n := testNode(t)
	w := openWork(t, n, filepath.Join(n.Root, "project"), "open")
	put(t, n, w, "rules", "AGENTS.md", strings.Repeat("x", 1<<20))
	r, e := n.Baseline(bg, w.ID)
	if e != nil {
		t.Fatal(e)
	}
	rules := r["rules"].([]Result)
	if len(rules) != 1 || rules[0]["truncated"] != true || len(rules[0]["content"].(string)) != 16384 {
		t.Fatalf("unbounded rules %#v", rules)
	}
}
