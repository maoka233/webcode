package node

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

func (n *Node) OpenWork(ctx context.Context, in OpenInput) (Result, error) {
	if err := validateDetailRules(in.Detail, in.KnownRules); err != nil {
		return nil, err
	}
	if in.NodeID != "" && in.NodeID != n.NodeID {
		return nil, fail("node_mismatch", "explicit node_id does not match this node")
	}
	if in.WorkID != "" {
		if in.Path != "" || in.Goal != "" {
			return nil, fail("invalid_arguments", "resume uses work_id only; cannot silently retarget a work")
		}
		return n.baselineView(ctx, in.WorkID, in.Detail, in.KnownRules)
	}
	if !filepath.IsAbs(in.Path) {
		return nil, fail("invalid_path", "new workspace requires an absolute existing directory")
	}
	if e := validOperation(in.OperationID); e != nil {
		return nil, e
	}
	if e := requireLimit(in.Goal, 4096, "goal"); e != nil {
		return nil, e
	}
	path, e := resolve(n.Root, in.Path, false)
	if e != nil {
		return nil, e
	}
	info, e := os.Stat(path)
	if e != nil {
		return nil, e
	}
	if !info.IsDir() {
		return nil, fail("not_directory", "workspace must be a directory")
	}
	workspaceID := "ws_" + digest([]byte(n.NodeID + "\x00" + path))[:24]
	fp := fingerprint([]any{"workspace_open", path, in.Goal})
	tx, e := n.DB.BeginTx(ctx, nil)
	if e != nil {
		return nil, e
	}
	defer tx.Rollback()
	var previous, workID string
	e = tx.QueryRow("SELECT fingerprint,work_id FROM operations WHERE id=?", in.OperationID).Scan(&previous, &workID)
	if e == nil {
		tx.Rollback()
		if previous != fp {
			return nil, fail("operation_conflict", "operation_id already used with different arguments")
		}
		return n.baselineView(ctx, workID, in.Detail, in.KnownRules)
	}
	if !errors.Is(e, sql.ErrNoRows) {
		return nil, e
	}
	if _, e = tx.Exec("INSERT OR IGNORE INTO workspaces(id,path) VALUES(?,?)", workspaceID, path); e != nil {
		return nil, e
	}
	workID = id("work_")
	if _, e = tx.Exec("INSERT INTO works(id,workspace_id,goal,created) VALUES(?,?,?,?)", workID, workspaceID, in.Goal, now()); e != nil {
		return nil, e
	}
	if _, e = tx.Exec("INSERT INTO operations(id,work_id,kind,fingerprint,state,result,created) VALUES(?,?,'workspace_open',?,'done',?,?)", in.OperationID, workID, fp, encodeOutcome(Result{"work_id": workID}, nil), now()); e != nil {
		return nil, e
	}
	if e = recordOperationTrace(ctx, tx, in.OperationID); e != nil {
		return nil, e
	}
	if e = tx.Commit(); e != nil {
		return nil, e
	}
	return n.baselineView(ctx, workID, in.Detail, in.KnownRules)
}
func (n *Node) Baseline(ctx context.Context, workID string) (Result, error) {
	w, e := n.Work(ctx, workID)
	if e != nil {
		return nil, e
	}
	rules := rulesFor(w.Path, w.Path)
	entries, _ := os.ReadDir(w.Path)
	top := []string{}
	for i, x := range entries {
		if i >= 100 {
			break
		}
		name := x.Name()
		if x.IsDir() {
			name += "/"
		}
		top = append(top, name)
	}
	checkpoints, e := n.checkpoints(ctx, workID)
	if e != nil {
		return nil, e
	}
	jobs, e := n.listJobs(ctx, workID, 20)
	if e != nil {
		return nil, e
	}
	recovery, e := n.workRecovery(ctx, w)
	if e != nil {
		return nil, e
	}
	skills := []Result{}
	for _, dir := range []string{".agents/skills", ".pi/skills"} {
		items, _ := os.ReadDir(filepath.Join(w.Path, dir))
		for _, item := range items {
			if len(skills) >= 40 {
				break
			}
			f := filepath.Join(w.Path, dir, item.Name(), "SKILL.md")
			if item.IsDir() {
				if st, err := os.Stat(f); err == nil && st.Mode().IsRegular() {
					skills = append(skills, Result{"name": item.Name(), "path": f})
				}
			}
		}
	}
	return Result{"work": w, "git": gitBaseline(ctx, w.Path), "rules": rules, "skills": skills, "entries": top, "entries_truncated": len(entries) > 100, "checkpoints": checkpoints, "jobs": jobs, "recovery": recovery, "default_shell": defaultShell(), "operating_system": runtime.GOOS, "execution_boundary": "commands run with the node OS user's privileges; workspaces are not security sandboxes"}, nil
}
func (n *Node) Context(ctx context.Context, in ContextInput) (Result, error) {
	if err := validateDetailRules(in.Detail, nil); err != nil {
		return nil, err
	}
	if in.NodeID != "" && in.NodeID != n.NodeID {
		return nil, fail("node_mismatch", "explicit node_id does not match this node")
	}
	selector, selected, err := ParseContextSelector(in.Query)
	if err != nil {
		return nil, err
	}
	if selected {
		return n.recoverContext(ctx, in, selector)
	}
	rows, e := n.DB.QueryContext(ctx, "SELECT w.id,w.workspace_id,s.path,w.goal,w.created FROM works w JOIN workspaces s ON s.id=w.workspace_id WHERE instr(lower(w.goal),lower(?))>0 OR instr(lower(s.path),lower(?))>0 ORDER BY w.created DESC,w.id LIMIT 51", in.Query, in.Query)
	if e != nil {
		return nil, e
	}
	works := []Work{}
	for rows.Next() {
		w := Work{NodeID: n.NodeID}
		if e = rows.Scan(&w.ID, &w.WorkspaceID, &w.Path, &w.Goal, &w.Created); e != nil {
			rows.Close()
			return nil, e
		}
		works = append(works, w)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return nil, e
	}
	truncated := len(works) > 50
	if truncated {
		works = works[:50]
	}
	jobs, jobsMore, e := n.contextJobs(ctx, in.Query, in.Detail)
	if e != nil {
		return nil, e
	}
	leases := []Result{}
	lr, e := n.DB.QueryContext(ctx, "SELECT workspace_id,owner,kind FROM leases ORDER BY workspace_id LIMIT 100")
	if e != nil {
		return nil, e
	}
	for lr.Next() {
		var a, b, c string
		if e = lr.Scan(&a, &b, &c); e != nil {
			lr.Close()
			return nil, e
		}
		leases = append(leases, Result{"workspace_id": a, "owner": b, "kind": c})
	}
	e = lr.Err()
	lr.Close()
	if e != nil {
		return nil, e
	}
	return Result{"node_id": n.NodeID, "instance_id": n.InstanceID, "version": Version, "build": RuntimeBuild(), "os": runtime.GOOS, "arch": runtime.GOARCH, "root": n.Root, "works": works, "works_truncated": truncated, "recent_jobs": jobs, "recent_jobs_truncated": jobsMore, "detail": normalizedDetail(in.Detail), "writer_leases": leases, "capabilities": Result{"persistent_jobs": true, "stdin_pipe": true, "pty": false, "gateway": false, "browser": false, "computer_native_platform": runtime.GOOS == "darwin", "computer_enabled": os.Getenv("WEBCODE_COMPUTER") == "1", "computer_permissions": "not_probed", "computer_backend": computerBackend(), "computer_desktop_help": "computer_observe tool=help; Peekaboo delegates AX/window/menu work to its configured GUI Bridge, native is explicit rollback only"}, "recovery_help": recoveryHelp(), "resume": "Use read-only context query=work:<work_id> to recover an existing work. No default workspace or ChatGPT chat ID is assumed; workspace_open is only needed to create new work or for legacy resume"}, nil
}
func rulesFor(root, target string) []Result {
	result := []Result{}
	info, e := os.Stat(target)
	if e == nil && !info.IsDir() {
		target = filepath.Dir(target)
	}
	rel, e := filepath.Rel(root, target)
	if e != nil || !within(root, target) {
		return result
	}
	dirs := []string{root}
	cursor := root
	if rel != "." {
		for _, part := range strings.Split(rel, string(filepath.Separator)) {
			cursor = filepath.Join(cursor, part)
			dirs = append(dirs, cursor)
		}
	}
	for _, dir := range dirs {
		f, e := resolve(root, filepath.Join(dir, "AGENTS.md"), false)
		if e != nil {
			continue
		}
		file, e := os.Open(f)
		if e != nil {
			continue
		}
		st, e := file.Stat()
		if e != nil || !st.Mode().IsRegular() {
			file.Close()
			continue
		}
		b, e := io.ReadAll(io.LimitReader(file, 16385))
		file.Close()
		if e != nil {
			continue
		}
		cut := len(b) > 16384
		if cut {
			b = b[:16384]
		}
		result = append(result, Result{"path": f, "content": strings.ToValidUTF8(string(b), "�"), "sha256": digest(b), "truncated": cut})
	}
	return result
}

type limitedBuffer struct {
	buf       []byte
	limit     int
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	remaining := b.limit - len(b.buf)
	if remaining < 0 {
		remaining = 0
	}
	if len(p) > remaining {
		p = p[:remaining]
		b.truncated = true
	}
	b.buf = append(b.buf, p...)
	return n, nil
}
func gitBaseline(ctx context.Context, path string) Result {
	result := Result{}
	for _, q := range []struct {
		name string
		args []string
	}{{"root", []string{"rev-parse", "--show-toplevel"}}, {"head", []string{"rev-parse", "HEAD"}}, {"branch", []string{"branch", "--show-current"}}, {"status", []string{"status", "--short", "--untracked-files=normal"}}} {
		c, cancel := context.WithTimeout(ctx, 3*time.Second)
		cmd := exec.CommandContext(c, "git", append([]string{"--no-optional-locks", "-C", path}, q.args...)...)
		b := &limitedBuffer{limit: 8192}
		cmd.Stdout = b
		cmd.Stderr = b
		e := cmd.Run()
		timedOut := errors.Is(c.Err(), context.DeadlineExceeded)
		cancel()
		entry := Result{"output": strings.TrimSpace(string(b.buf)), "truncated": b.truncated, "ok": e == nil}
		if e != nil {
			entry["error"] = e.Error()
			entry["timed_out"] = timedOut
		}
		result[q.name] = entry
		if e != nil && q.name == "root" {
			break
		}
	}
	return result
}
func (n *Node) checkpoints(ctx context.Context, workID string) ([]Result, error) {
	rows, e := n.DB.QueryContext(ctx, "SELECT id,summary,next_step,evidence,created FROM checkpoints WHERE work_id=? ORDER BY created DESC,id DESC LIMIT 5", workID)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	r := []Result{}
	for rows.Next() {
		var a, b, c, d string
		var t int64
		if e = rows.Scan(&a, &b, &c, &d, &t); e != nil {
			return nil, e
		}
		r = append(r, Result{"checkpoint_id": a, "summary": b, "next_step": c, "evidence_json": d, "created_at_ms": t, "source": "model_authored; revalidate against current files and job exit codes"})
	}
	return r, rows.Err()
}
func (n *Node) Checkpoint(ctx context.Context, in CheckpointInput) (Result, error) {
	if e := requireLimit(in.Summary, 8192, "summary"); e != nil {
		return nil, e
	}
	if e := requireLimit(in.NextStep, 4096, "next_step"); e != nil {
		return nil, e
	}
	if len(in.Evidence) > 50 || len(marshal(in.Evidence)) > 8192 {
		return nil, fail("input_too_large", "evidence too large")
	}
	return n.mutation(ctx, in.WorkID, in.OperationID, "checkpoint", in, false, func(w Work) (Result, error) {
		cid := id("cp_")
		_, e := n.DB.Exec("INSERT INTO checkpoints(id,work_id,operation_id,summary,next_step,evidence,created) VALUES(?,?,?,?,?,?,?)", cid, w.ID, in.OperationID, in.Summary, in.NextStep, marshal(in.Evidence), now())
		return Result{"checkpoint_id": cid, "work_id": w.ID, "source": "model_authored"}, e
	})
}
func describeWork(w Work) string { return fmt.Sprintf("%s:%s (%s)", w.NodeID, w.Path, w.ID) }
