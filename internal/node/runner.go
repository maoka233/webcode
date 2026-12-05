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
	"sync"
	"time"
)

const maxJobLogBytes int64 = 64 << 20

type cappedLog struct {
	mu               sync.Mutex
	file             *os.File
	written, dropped int64
	err              error
}

func (l *cappedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	total := len(p)
	remaining := maxJobLogBytes - l.written
	keep := len(p)
	if int64(keep) > remaining {
		keep = int(remaining)
	}
	if keep > 0 {
		n, e := l.file.Write(p[:keep])
		l.written += int64(n)
		if e != nil {
			l.err = e
			return n, e
		}
	}
	l.dropped += int64(total - keep)
	return total, nil
}
func (l *cappedLog) snapshot() (int64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.dropped, l.err
}

type inputDelivery struct {
	seq   int64
	text  string
	close bool
}
type inputResult struct {
	seq int64
	err error
}

func (n *Node) claimInput(jid string) (*inputDelivery, error) {
	tx, e := n.DB.Begin()
	if e != nil {
		return nil, e
	}
	defer tx.Rollback()
	var d inputDelivery
	e = tx.QueryRow("SELECT seq,text,close_stdin FROM inputs WHERE job_id=? AND state='queued' ORDER BY seq LIMIT 1", jid).Scan(&d.seq, &d.text, &d.close)
	if errors.Is(e, sql.ErrNoRows) {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	if _, e = tx.Exec("UPDATE inputs SET state='delivering' WHERE seq=? AND state='queued'", d.seq); e != nil {
		return nil, e
	}
	if e = tx.Commit(); e != nil {
		return nil, e
	}
	return &d, nil
}

// RunJob is invoked in a separate OS process. It owns exactly one claimed job.
// It never replays a starting/running job after a crash: those outcomes are unknown.
func (n *Node) RunJob(jid string) error {
	j, e := scanJob(n.DB.QueryRow("SELECT "+jobColumns+" FROM jobs WHERE id=?", jid))
	if e != nil {
		return e
	}
	result, e := n.DB.Exec("UPDATE jobs SET state='starting',runner_pid=?,heartbeat=? WHERE id=? AND state='queued'", os.Getpid(), now(), jid)
	if e != nil {
		return e
	}
	count, e := result.RowsAffected()
	if e != nil {
		return e
	}
	if count != 1 {
		return fail("job_already_claimed", "runner will not replay an already claimed job")
	}
	startedFailure := func(err error) error {
		return n.finishJob(jid, "failed", nil, "command was not started: "+err.Error(), 0)
	}
	current, e := n.getJob(context.Background(), j.WorkID, jid)
	if e != nil {
		return startedFailure(e)
	}
	if current.CancelRequested {
		return n.finishJob(jid, "cancelled", nil, "cancelled before command start", 0)
	}
	if e = os.MkdirAll(n.jobDir(jid), 0700); e != nil {
		return startedFailure(e)
	}
	output, e := os.OpenFile(filepath.Join(n.jobDir(jid), "output.log"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return startedFailure(e)
	}
	defer output.Close()
	log := &cappedLog{file: output}
	cmd := exec.Command(j.Shell, shellArgs(j.Command)...)
	cmd.Dir = j.Cwd
	cmd.Stdout = log
	cmd.Stderr = log
	cmd.WaitDelay = 2 * time.Second
	prepareCommand(cmd, j.Shell, j.Command)
	var stdin io.WriteCloser
	if j.Interactive {
		stdin, e = cmd.StdinPipe()
		if e != nil {
			return startedFailure(e)
		}
		defer stdin.Close()
	}
	if e = cmd.Start(); e != nil {
		return startedFailure(e)
	}
	if _, e = n.DB.Exec("UPDATE jobs SET state='running',pid=?,heartbeat=? WHERE id=?", cmd.Process.Pid, now(), jid); e != nil {
		_ = terminateCommand(cmd, true)
		_ = cmd.Wait()
		return e
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	inputDone := make(chan inputResult, 1)
	inputBusy := false
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	deadline := time.Now().Add(time.Duration(j.TimeoutMS) * time.Millisecond)
	stopping := ""
	var stopAt time.Time
	lastSync := time.Now()
	stop := func(state string) {
		if stopping != "" {
			return
		}
		stopping = state
		stopAt = time.Now()
		_ = terminateCommand(cmd, false)
		_, _ = n.DB.Exec("UPDATE jobs SET state='cancelling' WHERE id=?", jid)
	}
	for {
		select {
		case waitErr := <-done:
			// Do not intentionally leave normal job descendants behind after the shell exits.
			_ = terminateCommand(cmd, true)
			if stdin != nil {
				_ = stdin.Close()
			}
			if inputBusy {
				select {
				case delivered := <-inputDone:
					n.ackInput(delivered)
				case <-time.After(time.Second):
				}
			}
			dropped, logErr := log.snapshot()
			syncErr := output.Sync()
			state := "succeeded"
			message := ""
			code := cmd.ProcessState.ExitCode()
			if stopping != "" {
				state = stopping
			} else if waitErr != nil {
				state = "failed"
				message = waitErr.Error()
			}
			if logErr != nil || syncErr != nil {
				state = "failed"
				message = fmt.Sprintf("log write/sync failed: %v / %v", logErr, syncErr)
			}
			return n.finishJob(jid, state, &code, message, dropped)
		case delivered := <-inputDone:
			inputBusy = false
			if e = n.ackInput(delivered); e != nil {
				stop("failed")
			}
		case <-tick.C:
			dropped, _ := log.snapshot()
			var cancel bool
			e = n.DB.QueryRow("SELECT cancel_requested FROM jobs WHERE id=?", jid).Scan(&cancel)
			if e != nil {
				stop("failed")
			} else if cancel {
				stop("cancelled")
			}
			if !time.Now().Before(deadline) {
				stop("timed_out")
			}
			if stopping != "" && time.Since(stopAt) > time.Second {
				_ = terminateCommand(cmd, true)
			}
			if _, e = n.DB.Exec("UPDATE jobs SET heartbeat=?,dropped_bytes=? WHERE id=?", now(), dropped, jid); e != nil {
				stop("failed")
			}
			if time.Since(lastSync) >= time.Second {
				if e = output.Sync(); e != nil {
					stop("failed")
				}
				lastSync = time.Now()
			}
			if j.Interactive && !inputBusy && stopping == "" {
				delivery, err := n.claimInput(jid)
				if err != nil {
					stop("failed")
					continue
				}
				if delivery != nil {
					inputBusy = true
					go func(d inputDelivery) {
						_, err := io.WriteString(stdin, d.text)
						if err == nil && d.close {
							err = stdin.Close()
						}
						inputDone <- inputResult{seq: d.seq, err: err}
					}(*delivery)
				}
			}
		}
	}
}
func (n *Node) ackInput(r inputResult) error {
	state := "delivered_to_pipe"
	message := ""
	if r.err != nil {
		state = "delivery_failed"
		message = r.err.Error()
	}
	_, e := n.DB.Exec("UPDATE inputs SET state=?,error=? WHERE seq=? AND state='delivering'", state, message, r.seq)
	return e
}
