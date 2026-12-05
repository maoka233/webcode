package node

import (
	"context"
	"errors"
	"time"
)

func validateWaitMode(mode string) error {
	switch mode {
	case "", "auto", "data", "completion":
		return nil
	}
	return fail("invalid_wait_mode", "wait_mode must be auto, data, or completion")
}
func leaseBudget(value *int) (time.Duration, error) {
	ms := 1000
	if value != nil {
		ms = *value
	}
	if ms < 0 || ms > 5000 {
		return 0, fail("invalid_lease_wait", "lease_wait_ms must be 0-5000; omitted means 1000")
	}
	return time.Duration(ms) * time.Millisecond, nil
}

// This is bounded admission waiting, NOT a durable FIFO or a background job.
// Retry only a refusal that happened before intent/side effects. Never replay an
// uncertain operation, steal a lease, classify shell text, or ignore cancellation.
func withWorkspaceWait(ctx context.Context, budget time.Duration, fn func() (Result, error)) (Result, error) {
	start := time.Now()
	deadline := start.Add(budget)
	retried := false
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		waited := time.Since(start).Milliseconds()
		out, err := fn()
		var f *Fault
		if !errors.As(err, &f) || f.Code != "workspace_busy" || f.Details["requested_operation_started"] != false {
			if retried && out != nil {
				out["lease_waited_ms"] = waited
			}
			return out, err
		}
		left := time.Until(deadline)
		if left <= 0 {
			f.Details["waited_ms"] = time.Since(start).Milliseconds()
			f.Details["queue_persisted"] = false
			return out, err
		}
		delay := min(left, 100*time.Millisecond)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
		retried = true
	}
}
