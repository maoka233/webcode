package computer

import (
	"context"
	"errors"
	"os"
)

func (e *Engine) Observe(ctx context.Context, in ObserveInput) (*Observation, error) {
	if err := e.checkWork(ctx, in.WorkID); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	gate, err := takeGate(e.cfg.Directory)
	if err != nil {
		return nil, err
	}
	defer gate.Close()
	s, err := e.state()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, BatchTimeout)
	defer cancel()
	return e.capture(ctx, in.WorkID, in.DisplayID, s)
}
func (e *Engine) capture(ctx context.Context, work string, display uint32, s desktopState) (*Observation, error) {
	f, err := e.cfg.Driver.Capture(ctx, display)
	if err != nil {
		return nil, err
	}
	if err = validateFrame(f); err != nil {
		return nil, err
	}
	id, err := randomID("obs_")
	if err != nil {
		return nil, err
	}
	o := &Observation{ID: id, WorkID: work, Namespace: e.cfg.Namespace, Generation: s.Generation, CapturedAtMS: e.nowMS(), Frame: f, Paused: e.paused()}
	if s.UntilMS > e.nowMS() {
		o.LeaseOwner = s.Owner
		o.LeaseUntilMS = s.UntilMS
	}
	// Only metadata is retained. Screenshots and typed text are not journaled.
	if err = writeJSON(e.observationPath(work), o); err != nil {
		return nil, err
	}
	return o, nil
}

func (e *Engine) Act(ctx context.Context, in ActInput) (Result, error) {
	result := Result{OperationID: in.OperationID}
	if err := e.checkWork(ctx, in.WorkID); err != nil {
		return result, err
	}
	if err := requireID(in.OperationID); err != nil {
		return result, err
	}
	if in.Mode == "" {
		in.Mode = "actions"
	}
	switch in.Mode {
	case "actions":
		if err := requireID(in.ObservationID); err != nil {
			return result, err
		}
		if err := validateActions(in.Actions); err != nil {
			return result, err
		}
	case "release":
		if len(in.Actions) != 0 || in.ObservationID != "" {
			return result, fault("invalid_release", "release takes no actions or observation_id")
		}
	default:
		return result, fault("invalid_mode", "mode must be actions or release")
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	gate, err := takeGate(e.cfg.Directory)
	if err != nil {
		return result, err
	}
	defer gate.Close()
	fp := hash(in)
	opPath := e.operationPath(in.OperationID)
	var previous operationRecord
	err = readJSON(opPath, &previous)
	if err == nil {
		if previous.Fingerprint != fp {
			return result, fault("operation_conflict", "operation_id was used with different arguments")
		}
		if previous.Status != "done" {
			result.State = "unknown"
			result.Replayed = true
			result.Error = AsFault(fault("outcome_unknown", "an unfinished intent exists; observe and inspect, never replay this input"))
			return result, result.Error
		}
		result = previous.Result
		result.Replayed = true
		if result.Observation != nil {
			result.Observation.Frame.Image = nil
			result.ScreenshotNotReplayed = true
		}
		if result.Error != nil {
			return result, result.Error
		}
		return result, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return result, err
	}
	if err = e.operationCapacity(); err != nil {
		return result, err
	}
	s, err := e.state()
	if err != nil {
		return result, err
	}
	if s.Owner != "" && s.Owner != e.owner(in.WorkID) && s.UntilMS > e.nowMS() {
		return result, fault("desktop_owned", "another work owns this login desktop; release it or wait for its lease")
	}
	var observation Observation
	var mapped []Action
	ctx, cancel := context.WithTimeout(ctx, nativeActionTimeout(in.Actions))
	defer cancel()
	if in.Mode == "actions" {
		if e.paused() {
			return result, fault("desktop_paused", "local operator paused computer use; only an explicit local resume may clear it")
		}
		if err = readJSON(e.observationPath(in.WorkID), &observation); err != nil {
			return result, fault("observation_required", "obtain a fresh observation for this work before acting")
		}
		age := e.nowMS() - observation.CapturedAtMS
		if observation.ID != in.ObservationID || observation.Namespace != e.cfg.Namespace || observation.WorkID != in.WorkID || observation.Generation != s.Generation || age < 0 || age > ObservationTTL.Milliseconds() {
			return result, fault("observation_stale", "the observation is stale, superseded, or belongs to another desktop generation")
		}
		current, inspectErr := e.cfg.Driver.Inspect(ctx, observation.Frame.Desktop.Display.ID)
		if inspectErr != nil {
			return result, inspectErr
		}
		if err = validDesktop(current); err != nil {
			return result, err
		}
		if !current.InputAllowed {
			return result, fault("input_permission_required", "grant Accessibility permission to the native helper")
		}
		if !current.ScreenAllowed {
			return result, fault("screen_permission_required", "screen capture permission was revoked")
		}
		if !sameDesktop(observation.Frame.Desktop, current) {
			return result, fault("desktop_changed", "foreground application, login session, or display geometry changed; observe again")
		}
		mapped, err = mapActions(in.Actions, observation.Frame)
		if err != nil {
			return result, err
		}
	}
	record := operationRecord{Fingerprint: fp, Status: "pending", CreatedAtMS: e.nowMS(), Result: result}
	// Commit intent before invalidating observations and before any input event.
	if err = writeJSON(opPath, record); err != nil {
		return result, err
	}
	s.Generation++
	if in.Mode == "release" {
		s.Owner = ""
		s.UntilMS = 0
	} else {
		s.Owner = e.owner(in.WorkID)
		s.UntilMS = e.nowMS() + LeaseTTL.Milliseconds()
	}
	if err = e.saveState(s); err != nil {
		return result, fault("outcome_unknown", "intent was saved but desktop state finalization failed; no automatic retry")
	}
	if in.Mode == "release" {
		result.State = "released"
	} else {
		d, executeErr := e.cfg.Driver.Execute(ctx, observation.Frame.Desktop, mapped, gate, e.stopPath())
		if d.Completed < 0 || d.Completed > len(in.Actions) {
			d.Completed = 0
			executeErr = fault("invalid_native_result", "helper returned an impossible action count")
		}
		result.ActionsDispatched = d.Completed
		result.MouseHold = d.MouseHold
		switch {
		case executeErr != nil:
			result.State = "unknown"
			result.Error = AsFault(fault("native_outcome_unknown", "native dispatch was not fully confirmed; inspect the desktop before any new input"))
		case d.Error != nil:
			result.State = "partial"
			if d.Completed == 0 && d.MouseHold == nil {
				result.State = "cancelled"
			}
			result.Error = d.Error
		case d.Completed != len(in.Actions):
			result.State = "unknown"
			result.Error = AsFault(fault("native_outcome_unknown", "native action count is incomplete"))
		default:
			result.State = "input_dispatched"
		}
	}
	// Record the confirmed input count BEFORE taking the post-action screenshot.
	record.Status = "done"
	record.Result = result
	if err = writeJSON(opPath, record); err != nil {
		return result, fault("outcome_unknown", "input may have been sent but final result could not be persisted")
	}
	if in.Mode == "actions" {
		if ctx.Err() == nil {
			after, captureErr := e.capture(ctx, in.WorkID, observation.Frame.Desktop.Display.ID, s)
			if captureErr == nil {
				result.Observation = after
			} else if result.Error == nil {
				result.Error = AsFault(fault("post_capture_failed", "input was dispatched, but the follow-up screenshot failed; use computer_observe"))
			}
		} else if result.Error == nil {
			result.Error = AsFault(fault("post_capture_cancelled", "input dispatch was recorded; follow-up screenshot cancelled"))
		}
		record.Result = result
		if err = writeJSON(opPath, record); err != nil {
			return result, fault("outcome_unknown", "final observation could not be persisted; inspect the existing operation before new input")
		}
	}
	if result.Error != nil {
		return result, result.Error
	}
	return result, nil
}
