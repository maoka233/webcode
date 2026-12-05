package node

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"unicode/utf8"
)

// Continuation is generated from real job state, not from a model's summary.
// Cursors belong to the caller; providing a suggestion never consumes output.
func jobContinuation(j Job, cursor int64, hasMore bool) Result {
	if !hasMore && terminal(j.State) {
		return nil
	}
	wait := 10000
	mode := "completion"
	if j.Interactive {
		wait = 1000
		mode = "data"
	}
	if hasMore || j.observedState() == "unknown" {
		wait = 0
		mode = "data"
	}
	r := Result{"tool": "job_read", "arguments": JobReadInput{WorkID: j.WorkID, JobID: j.ID, Cursor: cursor, WaitMS: wait, WaitMode: mode}}
	if j.observedState() == "unknown" {
		r["reason"] = "Heartbeat is stale. Inspect this job; do not launch a replacement or release its lease automatically."
	} else if hasMore {
		r["reason"] = "More output remains; continue from this byte cursor."
	} else if j.Interactive {
		r["reason"] = "Job is still active. Read its output; use job_input only when input is needed."
	} else {
		r["reason"] = "Job is still active. Continue reading this job rather than rerunning the command."
	}
	return r
}

func (n *Node) recoveryJobs(ctx context.Context, query string, args ...any) ([]Job, error) {
	rows, err := n.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	jobs := []Job{}
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, j)
	}
	return jobs, rows.Err()
}

// jobTail deliberately keeps the byte offsets in the original log. Skip an
// incomplete leading UTF-8 rune, never truncate the underlying evidence.
func (n *Node) jobTail(ctx context.Context, j Job) (Result, error) {
	const maxTail = 4096
	start := int64(0)
	f, err := os.Open(filepath.Join(n.jobDir(j.ID), "output.log"))
	if err == nil {
		st, statErr := f.Stat()
		if statErr != nil {
			f.Close()
			return nil, statErr
		}
		if st.Size() > maxTail {
			start = st.Size() - maxTail
			var prefix [4]byte
			count, _ := f.ReadAt(prefix[:], start)
			for i := 0; i < count && !utf8.RuneStart(prefix[i]); i++ {
				start++
			}
		}
		f.Close()
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	r, err := n.ReadJob(ctx, JobReadInput{WorkID: j.WorkID, JobID: j.ID, Cursor: start, MaxBytes: maxTail})
	if err != nil {
		return nil, err
	}
	r["output_is_tail"] = start > 0
	r["earlier_output_available"] = start > 0
	return r, nil
}

func (n *Node) workRecovery(ctx context.Context, w Work) (Result, error) {
	// Query unfinished jobs separately: a long-running job must not disappear
	// behind the twenty most recent finished jobs returned in the baseline.
	active, err := n.recoveryJobs(ctx, "SELECT "+jobColumns+" FROM jobs WHERE work_id=? AND state NOT IN ('succeeded','failed','cancelled','timed_out') ORDER BY created DESC,id LIMIT 11", w.ID)
	if err != nil {
		return nil, err
	}
	truncated := len(active) > 10
	if truncated {
		active = active[:10]
	}
	activeResults := []Result{}
	for _, j := range active {
		r, err := n.jobTail(ctx, j)
		if err != nil {
			return nil, err
		}
		activeResults = append(activeResults, r)
	}
	finished, err := n.recoveryJobs(ctx, "SELECT "+jobColumns+" FROM jobs WHERE work_id=? AND state IN ('succeeded','failed','cancelled','timed_out') ORDER BY finished DESC,created DESC,id LIMIT 1", w.ID)
	if err != nil {
		return nil, err
	}
	var latest Result
	if len(finished) != 0 {
		latest, err = n.jobTail(ctx, finished[0])
		if err != nil {
			return nil, err
		}
	}
	rows, err := n.DB.QueryContext(ctx, "SELECT id,kind,state,created FROM operations WHERE work_id=? ORDER BY created DESC,id LIMIT 12", w.ID)
	if err != nil {
		return nil, err
	}
	operations := []Result{}
	for rows.Next() {
		var id, kind, state string
		var created int64
		if err = rows.Scan(&id, &kind, &state, &created); err != nil {
			rows.Close()
			return nil, err
		}
		operations = append(operations, Result{"operation_id": id, "kind": kind, "intent_state": state, "created_at_ms": created})
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	rows, err = n.DB.QueryContext(ctx, "SELECT id,goal,created FROM works WHERE workspace_id=? AND id<>? ORDER BY created DESC,id LIMIT 5", w.WorkspaceID, w.ID)
	if err != nil {
		return nil, err
	}
	related := []Work{}
	for rows.Next() {
		other := Work{WorkspaceID: w.WorkspaceID, NodeID: w.NodeID, Path: w.Path}
		if err = rows.Scan(&other.ID, &other.Goal, &other.Created); err != nil {
			rows.Close()
			return nil, err
		}
		related = append(related, other)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	return Result{
		"source":                "server_observed; checkpoints remain model_authored",
		"work_id":               w.ID,
		"observed_at_ms":        now(),
		"active_jobs":           activeResults,
		"active_jobs_truncated": truncated,
		"latest_finished_job":   latest,
		"recent_operations":     operations,
		"related_works":         related,
		"guidance":              "Continue active jobs by their next_action. Inspect the latest finished job's exit code and output before editing again. A done operation intent is not proof that its command succeeded. Related works share this directory, not this task; resume their exact work_id only when their goal matches. Tail output does not replace the full log, available from cursor 0.",
	}, nil
}
