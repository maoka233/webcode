package node

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"
)

type Job struct {
	ID              string
	WorkID          string
	Command         string
	Cwd             string
	Shell           string
	TimeoutMS       int
	Interactive     bool
	State           string
	RunnerPID       int
	PID             int
	ExitCode        *int
	Created         int64
	Heartbeat       int64
	Finished        int64
	CancelRequested bool
	Error           string
	Dropped         int64
}

const jobColumns = "id,work_id,command,cwd,shell,timeout_ms,interactive,state,runner_pid,pid,exit_code,created,heartbeat,finished,cancel_requested,error,dropped_bytes"

func scanJob(row interface{ Scan(...any) error }) (Job, error) {
	var j Job
	e := row.Scan(&j.ID, &j.WorkID, &j.Command, &j.Cwd, &j.Shell, &j.TimeoutMS, &j.Interactive, &j.State, &j.RunnerPID, &j.PID, &j.ExitCode, &j.Created, &j.Heartbeat, &j.Finished, &j.CancelRequested, &j.Error, &j.Dropped)
	return j, e
}
func terminal(s string) bool {
	return s == "succeeded" || s == "failed" || s == "cancelled" || s == "timed_out"
}
func (j Job) observedState() string {
	if !terminal(j.State) && now()-j.Heartbeat > 10000 {
		return "unknown"
	}
	return j.State
}
func (j Job) result() Result {
	return Result{"job_id": j.ID, "work_id": j.WorkID, "state": j.observedState(), "persisted_state": j.State, "exit_code": j.ExitCode, "successful": j.State == "succeeded", "runner_pid": j.RunnerPID, "process_pid": j.PID, "created_at_ms": j.Created, "heartbeat_at_ms": j.Heartbeat, "finished_at_ms": j.Finished, "cancellation_requested": j.CancelRequested, "error_message": j.Error, "dropped_output_bytes": j.Dropped, "log_truncated": j.Dropped > 0, "interactive": j.Interactive}
}
func (n *Node) getJob(ctx context.Context, workID, jobID string) (Job, error) {
	j, e := scanJob(n.DB.QueryRowContext(ctx, "SELECT "+jobColumns+" FROM jobs WHERE id=? AND work_id=?", jobID, workID))
	if errors.Is(e, sql.ErrNoRows) {
		return j, fail("job_not_found", "job_id does not belong to the supplied work_id on this node")
	}
	return j, e
}
func (n *Node) listJobs(ctx context.Context, workID string, limit int) ([]Result, error) {
	rows, e := n.DB.QueryContext(ctx, "SELECT "+jobColumns+" FROM jobs WHERE (?='' OR work_id=?) ORDER BY created DESC,id LIMIT ?", workID, workID, limit)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	r := []Result{}
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		r = append(r, j.result())
	}
	return r, rows.Err()
}
func (n *Node) jobDir(jobID string) string { return filepath.Join(n.StateDir, "jobs", jobID) }
func (n *Node) Exec(ctx context.Context, in ExecInput) (Result, error) {
	budget, err := leaseBudget(in.LeaseWaitMS)
	if err != nil {
		return nil, err
	}
	in.LeaseWaitMS = nil
	return withWorkspaceWait(ctx, budget, func() (Result, error) { return n.execOnce(ctx, in) })
}

func (n *Node) execOnce(ctx context.Context, in ExecInput) (Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := validateWaitMode(in.WaitMode); err != nil {
		return nil, err
	}
	completion := in.WaitMode != "data"
	in.WaitMode = ""
	if e := validOperation(in.OperationID); e != nil {
		return nil, e
	}
	if strings.TrimSpace(in.Command) == "" {
		return nil, fail("invalid_arguments", "command is empty")
	}
	if e := requireLimit(in.Command, 65536, "command"); e != nil {
		return nil, e
	}
	if in.WaitMS < 0 {
		return nil, fail("invalid_wait", "wait_ms must be non-negative")
	}
	waitMS := bounded(in.WaitMS, 1000, 15000)
	in.WaitMS = 0
	if in.TimeoutMS < 0 || in.TimeoutMS > 86400000 {
		return nil, fail("invalid_timeout", "timeout_ms must be between 1 and 86400000, or omitted for 600000")
	}
	if in.TimeoutMS == 0 {
		in.TimeoutMS = 600000
	}
	if in.Cwd == "" {
		in.Cwd = "."
	}
	if in.Shell == "" {
		in.Shell = defaultShell()
	}
	w, e := n.Work(ctx, in.WorkID)
	if e != nil {
		return nil, e
	}
	fp := fingerprint([]any{"exec", in})
	tx, e := n.DB.BeginTx(ctx, nil)
	if e != nil {
		return nil, e
	}
	defer tx.Rollback()
	var prev, state, saved string
	e = tx.QueryRow("SELECT fingerprint,state,result FROM operations WHERE id=?", in.OperationID).Scan(&prev, &state, &saved)
	if e == nil {
		tx.Rollback()
		if prev != fp {
			return nil, fail("operation_conflict", "operation_id was already used for different arguments")
		}
		r, err := decodeOutcome(saved)
		if err != nil {
			return nil, err
		}
		jid, ok := r["job_id"].(string)
		if !ok {
			return nil, fail("outcome_unknown", "operation has no job handle")
		}
		return n.readJob(ctx, JobReadInput{WorkID: w.ID, JobID: jid, WaitMS: waitMS}, completion && !in.Interactive)
	}
	if !errors.Is(e, sql.ErrNoRows) {
		return nil, e
	}
	cwd, e := resolve(w.Path, in.Cwd, false)
	if e != nil {
		return nil, e
	}
	st, e := os.Stat(cwd)
	if e != nil {
		return nil, e
	}
	if !st.IsDir() {
		return nil, fail("not_directory", "cwd must be a directory")
	}
	shell, e := exec.LookPath(in.Shell)
	if e != nil {
		return nil, fail("shell_not_found", e.Error())
	}
	if runtime.GOOS == "windows" && !strings.EqualFold(filepath.Base(shell), "cmd.exe") {
		return nil, fail("shell_not_supported", "Windows prototype currently supports cmd.exe; invoke powershell explicitly within the command if needed")
	}
	jid := id("job_")
	if e = acquire(tx, w.WorkspaceID, jid, "exec"); e != nil {
		return nil, e
	}
	t := now()
	_, e = tx.Exec("INSERT INTO jobs(id,work_id,command,cwd,shell,timeout_ms,interactive,state,created,heartbeat) VALUES(?,?,?,?,?,?,?,'queued',?,?)", jid, w.ID, in.Command, cwd, shell, in.TimeoutMS, in.Interactive, t, t)
	if e != nil {
		return nil, e
	}
	_, e = tx.Exec("INSERT INTO operations(id,work_id,kind,fingerprint,state,result,created) VALUES(?,?,'exec',?,'done',?,?)", in.OperationID, w.ID, fp, encodeOutcome(Result{"job_id": jid}, nil), t)
	if e != nil {
		return nil, e
	}
	if e = recordOperationTrace(ctx, tx, in.OperationID); e != nil {
		return nil, e
	}
	if e = tx.Commit(); e != nil {
		return nil, e
	}
	if e = n.startRunner(jid); e != nil {
		if finishErr := n.finishJob(jid, "failed", nil, "runner did not start: "+e.Error(), 0); finishErr != nil {
			return nil, fail("outcome_unknown", finishErr.Error())
		}
	}
	return n.readJob(ctx, JobReadInput{WorkID: w.ID, JobID: jid, WaitMS: waitMS}, completion && !in.Interactive)
}
func (n *Node) startRunner(jid string) error {
	if e := os.MkdirAll(n.jobDir(jid), 0700); e != nil {
		return e
	}
	logFile, e := os.OpenFile(filepath.Join(n.jobDir(jid), "runner.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	defer logFile.Close()
	cmd := exec.Command(n.Executable, "runner", "--state", n.StateDir, "--job", jid)
	detach(cmd)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if e = cmd.Start(); e != nil {
		return e
	}
	// Wait only reaps the OS child. Neither the request nor this goroutine owns its lifetime.
	go func() { _ = cmd.Wait() }()
	return nil
}
func (n *Node) ReadJob(ctx context.Context, in JobReadInput) (Result, error) {
	return n.readJob(ctx, in, in.WaitMode != "data")
}

// Foreground exec coalesces output until completion or its response budget.
// Interactive prompts and explicit job_read retain first-data responsiveness.
func (n *Node) readJob(ctx context.Context, in JobReadInput, untilCompletion bool) (Result, error) {
	if err := validateWaitMode(in.WaitMode); err != nil {
		return nil, err
	}
	if in.WaitMS < 0 {
		return nil, fail("invalid_wait", "wait_ms must be non-negative")
	}
	if in.Cursor < 0 {
		return nil, fail("invalid_cursor", "cursor is a non-negative byte offset")
	}
	wait := bounded(in.WaitMS, 0, 15000)
	deadline := time.Now().Add(time.Duration(wait) * time.Millisecond)
	for {
		j, e := n.getJob(ctx, in.WorkID, in.JobID)
		if e != nil {
			return nil, e
		}
		path := filepath.Join(n.jobDir(j.ID), "output.log")
		st, e := os.Stat(path)
		size := int64(0)
		if e == nil {
			size = st.Size()
		} else if !os.IsNotExist(e) {
			return nil, e
		}
		if in.Cursor > size {
			return nil, fail("invalid_cursor", "cursor exceeds current log size")
		}
		dataReady := size > in.Cursor && (!untilCompletion || j.Interactive || size-in.Cursor >= int64(bounded(in.MaxBytes, 65536, 262144)))
		if dataReady || terminal(j.State) || j.observedState() == "unknown" || !time.Now().Before(deadline) {
			max := bounded(in.MaxBytes, 65536, 262144)
			output := []byte{}
			if size > in.Cursor {
				f, err := os.Open(path)
				if err != nil {
					return nil, err
				}
				buf := make([]byte, max+4)
				count, err := f.ReadAt(buf, in.Cursor)
				f.Close()
				if err != nil && err != io.EOF {
					return nil, err
				}
				readCount := count
				count = min(count, max)
				// At most three extra bytes complete a UTF-8 rune, even for a 1-byte page.
				for count < readCount && count < max+3 && !utf8.RuneStart(buf[count]) {
					count++
				}
				output = buf[:count]
			}
			r := j.result()
			origin, err := n.jobOrigin(ctx, j.WorkID, j.ID)
			if err != nil {
				return nil, err
			}
			for k, v := range origin {
				r[k] = v
			}
			r["output"] = strings.ToValidUTF8(string(output), "�")
			r["cursor"] = in.Cursor
			r["next_cursor"] = in.Cursor + int64(len(output))
			r["log_bytes"] = size
			r["has_more"] = in.Cursor+int64(len(output)) < size
			r["output_encoding"] = "UTF-8; invalid binary sequences are replaced; cursors count original bytes"
			inputs, err := n.inputStatuses(ctx, j.ID)
			if err != nil {
				return nil, err
			}
			r["inputs"] = inputs
			r["next_action"] = nil
			if next := jobContinuation(j, in.Cursor+int64(len(output)), in.Cursor+int64(len(output)) < size); next != nil {
				r["next_action"] = next
			}
			if j.observedState() == "unknown" {
				r["recovery"] = "runner heartbeat is stale; outcome is unknown, lease is retained; inspect the runner/host before manual reconciliation, do not replay"
			}
			return r, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}
func (n *Node) Input(ctx context.Context, in JobInput) (Result, error) {
	if len(in.Text) > 65536 {
		return nil, fail("input_too_large", "stdin input exceeds 64 KiB")
	}
	if in.Text == "" && !in.CloseStdin {
		return nil, fail("invalid_arguments", "provide text or close_stdin")
	}
	return n.mutation(ctx, in.WorkID, in.OperationID, "job_input", in, false, func(w Work) (Result, error) {
		j, e := n.getJob(context.Background(), w.ID, in.JobID)
		if e != nil {
			return nil, e
		}
		if !j.Interactive {
			return nil, fail("not_interactive", "job was started without interactive=true")
		}
		if terminal(j.State) || j.observedState() == "unknown" {
			return nil, fail("job_not_running", "cannot submit stdin to a completed or unresponsive job")
		}
		_, e = n.DB.Exec("INSERT INTO inputs(operation_id,job_id,text,close_stdin) VALUES(?,?,?,?)", in.OperationID, j.ID, in.Text, in.CloseStdin)
		return Result{"job_id": j.ID, "operation_id": in.OperationID, "input_state": "queued", "note": "queue acceptance is not delivery; job_read reports delivery status"}, e
	})
}
func (n *Node) inputStatuses(ctx context.Context, jid string) ([]Result, error) {
	rows, e := n.DB.QueryContext(ctx, "SELECT operation_id,state,error FROM inputs WHERE job_id=? ORDER BY seq DESC LIMIT 10", jid)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	r := []Result{}
	for rows.Next() {
		var a, b, c string
		if e = rows.Scan(&a, &b, &c); e != nil {
			return nil, e
		}
		r = append(r, Result{"operation_id": a, "state": b, "error": c})
	}
	return r, rows.Err()
}
func (n *Node) Cancel(ctx context.Context, in CancelInput) (Result, error) {
	return n.mutation(ctx, in.WorkID, in.OperationID, "job_cancel", in, false, func(w Work) (Result, error) {
		j, e := n.getJob(context.Background(), w.ID, in.JobID)
		if e != nil {
			return nil, e
		}
		if terminal(j.State) {
			return Result{"job_id": j.ID, "state": j.State, "already_finished": true}, nil
		}
		_, e = n.DB.Exec("UPDATE jobs SET cancel_requested=1 WHERE id=?", j.ID)
		return Result{"job_id": j.ID, "state": j.observedState(), "cancellation_requested": true, "note": "not yet confirmed stopped; query job_read for final status"}, e
	})
}
func (n *Node) finishJob(jid, state string, exit *int, message string, dropped int64) error {
	tx, e := n.DB.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	t := now()
	if _, e = tx.Exec("UPDATE jobs SET state=?,exit_code=?,error=?,finished=?,heartbeat=?,dropped_bytes=? WHERE id=?", state, exit, message, t, t, dropped, jid); e != nil {
		return e
	}
	if _, e = tx.Exec("DELETE FROM leases WHERE owner=? AND kind='exec'", jid); e != nil {
		return e
	}
	if _, e = tx.Exec("UPDATE inputs SET state='not_delivered',error='job finished before delivery' WHERE job_id=? AND state='queued'", jid); e != nil {
		return e
	}
	return tx.Commit()
}
