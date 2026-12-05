package node

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"webcode/internal/sqlitedsn"

	_ "modernc.org/sqlite"
)

type Node struct {
	DB                                             *sql.DB
	StateDir, NodeID, InstanceID, Root, Executable string
}

const schema = `
CREATE TABLE IF NOT EXISTS meta (key TEXT PRIMARY KEY,value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS workspaces (id TEXT PRIMARY KEY,path TEXT NOT NULL UNIQUE);
CREATE TABLE IF NOT EXISTS works (id TEXT PRIMARY KEY,workspace_id TEXT NOT NULL REFERENCES workspaces(id),goal TEXT NOT NULL,created INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS operations (id TEXT PRIMARY KEY,work_id TEXT NOT NULL,kind TEXT NOT NULL,fingerprint TEXT NOT NULL,state TEXT NOT NULL,result TEXT NOT NULL DEFAULT '',created INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS leases (workspace_id TEXT PRIMARY KEY REFERENCES workspaces(id),owner TEXT NOT NULL,kind TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS jobs (id TEXT PRIMARY KEY,work_id TEXT NOT NULL REFERENCES works(id),command TEXT NOT NULL,cwd TEXT NOT NULL,shell TEXT NOT NULL,timeout_ms INTEGER NOT NULL,interactive INTEGER NOT NULL,state TEXT NOT NULL,runner_pid INTEGER NOT NULL DEFAULT 0,pid INTEGER NOT NULL DEFAULT 0,exit_code INTEGER,created INTEGER NOT NULL,heartbeat INTEGER NOT NULL,finished INTEGER NOT NULL DEFAULT 0,cancel_requested INTEGER NOT NULL DEFAULT 0,error TEXT NOT NULL DEFAULT '',dropped_bytes INTEGER NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS jobs_by_work ON jobs(work_id,created DESC);
CREATE TABLE IF NOT EXISTS inputs (seq INTEGER PRIMARY KEY AUTOINCREMENT,operation_id TEXT NOT NULL UNIQUE,job_id TEXT NOT NULL REFERENCES jobs(id),text TEXT NOT NULL,close_stdin INTEGER NOT NULL,state TEXT NOT NULL DEFAULT 'queued',error TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS checkpoints (id TEXT PRIMARY KEY,work_id TEXT NOT NULL REFERENCES works(id),operation_id TEXT NOT NULL UNIQUE,summary TEXT NOT NULL,next_step TEXT NOT NULL,evidence TEXT NOT NULL,created INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS operation_traces (operation_id TEXT PRIMARY KEY REFERENCES operations(id),request_id TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS operations_by_work ON operations(work_id,created DESC,id DESC);
CREATE INDEX IF NOT EXISTS operations_by_job ON operations(json_extract(result,'$.data.job_id')) WHERE kind='exec' AND json_valid(result);
`

func Open(c Config) (*Node, error) {
	state, e := filepath.Abs(c.StateDir)
	if e != nil {
		return nil, e
	}
	if e = os.MkdirAll(filepath.Join(state, "jobs"), 0700); e != nil {
		return nil, e
	}
	if e = os.Chmod(state, 0700); e != nil {
		return nil, e
	}
	dsn := sqlitedsn.File(filepath.Join(state, "state.db"), "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=synchronous(FULL)&_txlock=immediate")
	db, e := sql.Open("sqlite", dsn)
	if e != nil {
		return nil, e
	}
	db.SetMaxOpenConns(1)
	var tx *sql.Tx
	closeErr := func(err error) (*Node, error) {
		if tx != nil {
			_ = tx.Rollback()
		}
		_ = db.Close()
		return nil, err
	}
	if _, e = db.Exec(schema); e != nil {
		return closeErr(e)
	}
	tx, e = db.Begin()
	if e != nil {
		return closeErr(e)
	}
	defer tx.Rollback()
	var version string
	e = tx.QueryRow("SELECT value FROM meta WHERE key='schema_version'").Scan(&version)
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		return closeErr(e)
	}
	if e == nil && version != "1" {
		return closeErr(fmt.Errorf("unsupported database schema %s", version))
	}
	get := func(k, supplied string) (string, error) {
		var value string
		err := tx.QueryRow("SELECT value FROM meta WHERE key=?", k).Scan(&value)
		if errors.Is(err, sql.ErrNoRows) {
			if supplied == "" {
				return "", fmt.Errorf("%s required to initialize state", k)
			}
			_, err = tx.Exec("INSERT INTO meta(key,value) VALUES(?,?)", k, supplied)
			return supplied, err
		}
		if err != nil {
			return "", err
		}
		if supplied != "" && value != supplied {
			return "", fmt.Errorf("state %s mismatch: stored %q, requested %q", k, value, supplied)
		}
		return value, nil
	}
	root := c.Root
	if root != "" {
		root, e = filepath.Abs(root)
		if e == nil {
			root, e = filepath.EvalSymlinks(root)
		}
		if e != nil {
			return closeErr(e)
		}
	}
	nodeID, e := get("node_id", c.NodeID)
	if e != nil {
		return closeErr(e)
	}
	root, e = get("root", root)
	if e != nil {
		return closeErr(e)
	}
	// Additive migration: existing work/job IDs remain unchanged. A fresh state
	// directory must not silently inherit another instance's routed work handles.
	var instanceID string
	e = tx.QueryRow("SELECT value FROM meta WHERE key='instance_id'").Scan(&instanceID)
	if errors.Is(e, sql.ErrNoRows) {
		instanceID = id("inst_")
		_, e = tx.Exec("INSERT INTO meta(key,value) VALUES('instance_id',?)", instanceID)
	}
	if e != nil {
		return closeErr(e)
	}
	if _, e = tx.Exec("INSERT OR IGNORE INTO meta(key,value) VALUES('schema_version','1')"); e != nil {
		return closeErr(e)
	}
	if e = tx.Commit(); e != nil {
		return closeErr(e)
	}
	if e = os.Chmod(filepath.Join(state, "state.db"), 0600); e != nil {
		return closeErr(e)
	}
	executable := c.Executable
	if executable == "" {
		executable, e = os.Executable()
		if e != nil {
			return closeErr(e)
		}
	}
	return &Node{DB: db, StateDir: state, NodeID: nodeID, InstanceID: instanceID, Root: root, Executable: executable}, nil
}
func (n *Node) Close() error { return n.DB.Close() }
func (n *Node) Work(ctx context.Context, workID string) (Work, error) {
	var w Work
	w.NodeID = n.NodeID
	e := n.DB.QueryRowContext(ctx, "SELECT w.id,w.workspace_id,s.path,w.goal,w.created FROM works w JOIN workspaces s ON s.id=w.workspace_id WHERE w.id=?", workID).Scan(&w.ID, &w.WorkspaceID, &w.Path, &w.Goal, &w.Created)
	if errors.Is(e, sql.ErrNoRows) {
		return w, fail("work_not_found", "explicit work_id is unknown on this node; call context or workspace_open")
	}
	return w, e
}

type outcome struct {
	Data  Result `json:"data,omitempty"`
	Error *Fault `json:"error,omitempty"`
}

func decodeOutcome(s string) (Result, error) {
	var o outcome
	if e := json.Unmarshal([]byte(s), &o); e != nil {
		return nil, e
	}
	if o.Error != nil {
		return nil, o.Error
	}
	return o.Data, nil
}
func encodeOutcome(r Result, err error) string {
	var f *Fault
	if err != nil && !errors.As(err, &f) {
		f = &Fault{Code: "operation_failed", Message: err.Error()}
	}
	return marshal(outcome{Data: r, Error: f})
}

// An unfinished intent is never automatically replayed. It may have changed files
// before a crash; keeping its lease prevents a second writer hiding that uncertainty.
func (n *Node) mutation(ctx context.Context, workID, operationID, kind string, input any, lease bool, fn func(Work) (Result, error)) (Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if e := validOperation(operationID); e != nil {
		return nil, e
	}
	w, e := n.Work(ctx, workID)
	if e != nil {
		return nil, e
	}
	fp := fingerprint([]any{workID, kind, input})
	tx, e := n.DB.BeginTx(ctx, nil)
	if e != nil {
		return nil, e
	}
	defer tx.Rollback()
	var previousFP, state, saved string
	e = tx.QueryRowContext(ctx, "SELECT fingerprint,state,result FROM operations WHERE id=?", operationID).Scan(&previousFP, &state, &saved)
	if e == nil {
		tx.Rollback()
		if previousFP != fp {
			return nil, fail("operation_conflict", "operation_id was already used with different arguments")
		}
		if state != "done" {
			return nil, fail("outcome_unknown", "prior intent has no confirmed result; inspect workspace before manual recovery, do not replay")
		}
		return decodeOutcome(saved)
	}
	if !errors.Is(e, sql.ErrNoRows) {
		return nil, e
	}
	if lease {
		if e = acquire(tx, w.WorkspaceID, operationID, kind); e != nil {
			return nil, e
		}
	}
	if _, e = tx.ExecContext(ctx, "INSERT INTO operations(id,work_id,kind,fingerprint,state,created) VALUES(?,?,?,?,'pending',?)", operationID, workID, kind, fp, now()); e != nil {
		return nil, e
	}
	if e = recordOperationTrace(ctx, tx, operationID); e != nil {
		return nil, e
	}
	if e = tx.Commit(); e != nil {
		return nil, e
	}
	r, opErr := fn(w)
	// Finalize even if the caller disconnected after its authorized intent committed.
	finish, e := n.DB.Begin()
	if e != nil {
		return nil, fail("outcome_unknown", e.Error())
	}
	defer finish.Rollback()
	if _, e = finish.Exec("UPDATE operations SET state='done',result=? WHERE id=?", encodeOutcome(r, opErr), operationID); e != nil {
		return nil, fail("outcome_unknown", e.Error())
	}
	if lease {
		if _, e = finish.Exec("DELETE FROM leases WHERE workspace_id=? AND owner=?", w.WorkspaceID, operationID); e != nil {
			return nil, fail("outcome_unknown", e.Error())
		}
	}
	if e = finish.Commit(); e != nil {
		return nil, fail("outcome_unknown", e.Error())
	}
	return r, opErr
}
func acquire(tx *sql.Tx, workspaceID, owner, kind string) error {
	var target string
	if e := tx.QueryRow("SELECT path FROM workspaces WHERE id=?", workspaceID).Scan(&target); e != nil {
		return e
	}
	rows, e := tx.Query("SELECT l.owner,s.path,l.kind FROM leases l JOIN workspaces s ON s.id=l.workspace_id")
	if e != nil {
		return e
	}
	for rows.Next() {
		var held, path, heldKind string
		if e = rows.Scan(&held, &path, &heldKind); e != nil {
			rows.Close()
			return e
		}
		if within(path, target) || within(target, path) {
			rows.Close()
			details := Result{"owner": held, "kind": heldKind, "path": path, "requested_operation_started": false}
			if heldKind == "exec" {
				var workID string
				if err := tx.QueryRow("SELECT work_id FROM jobs WHERE id=?", held).Scan(&workID); err == nil {
					details["next_action"] = Result{"tool": "job_read", "arguments": JobReadInput{WorkID: workID, JobID: held, WaitMS: 1000}}
				}
			}
			return &Fault{Code: "workspace_busy", Message: "overlapping workspace writer lease is held by " + held + "; inspect the blocker, then retry the same operation_id after it finishes", Details: details}
		}
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return e
	}
	_, e = tx.Exec("INSERT INTO leases(workspace_id,owner,kind) VALUES(?,?,?)", workspaceID, owner, kind)
	return e
}
func within(root, path string) bool {
	r, e := filepath.Rel(root, path)
	return e == nil && r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator)) && !filepath.IsAbs(r)
}

// Resolve through the nearest existing ancestor so symlinks do not silently select
// another workspace. This organizes file tools, not a sandbox for arbitrary exec.
func resolve(base, path string, allowMissing bool) (string, error) {
	if path == "" {
		path = "."
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(base, path)
	}
	path = filepath.Clean(path)
	cursor := path
	var suffix []string
	for {
		real, e := filepath.EvalSymlinks(cursor)
		if e == nil {
			for i := len(suffix) - 1; i >= 0; i-- {
				real = filepath.Join(real, suffix[i])
			}
			if !within(base, real) {
				return "", fail("path_outside_workspace", "open the intended workspace explicitly")
			}
			return real, nil
		}
		if !allowMissing || !os.IsNotExist(e) {
			return "", e
		}
		parent := filepath.Dir(cursor)
		if parent == cursor {
			return "", e
		}
		suffix = append(suffix, filepath.Base(cursor))
		cursor = parent
	}
}
