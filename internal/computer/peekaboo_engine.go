package computer

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"time"
)

// The delegated route reuses the same work validation, desktop gate, lease,
// operation ID directory and local pause as the native route. It keeps the
// backend's own snapshot/element semantics instead of guessing AX coordinates.
type peekObservation struct {
	ID           string         `json:"observation_id"`
	WorkID       string         `json:"work_id"`
	Namespace    string         `json:"namespace"`
	Backend      string         `json:"backend"`
	Generation   uint64         `json:"generation"`
	CapturedAtMS int64          `json:"captured_at_ms"`
	Snapshot     string         `json:"snapshot_id,omitempty"`
	Target       map[string]any `json:"target"`
}
type peekOperation struct {
	Fingerprint string         `json:"fingerprint"`
	Status      string         `json:"status"`
	Kind        string         `json:"kind"`
	CreatedAtMS int64          `json:"created_at_ms"`
	Result      map[string]any `json:"result"`
}

func cloneArguments(in map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range in {
		out[k] = v
	}
	return out
}
func peekSucceeded(out map[string]any) bool {
	raw, _ := out["backend_result"].(map[string]any)
	return raw["success"] == true
}
func peekTarget(in map[string]any) map[string]any {
	out := map[string]any{}
	for _, k := range []string{"app", "pid", "window_id", "window_title"} {
		if v, ok := in[k]; ok {
			out[k] = v
		}
	}
	return out
}

func (e *Engine) ObserveResult(ctx context.Context, in ObserveInput) (map[string]any, error) {
	if in.Tool == "display_status" {
		return e.displayStatus(ctx, in)
	}
	if in.Tool == "help" {
		name, _ := in.Arguments["tool"].(string)
		if help, ok := longPressHelp(name); ok {
			if err := e.checkWork(ctx, in.WorkID); err != nil {
				return nil, err
			}
			return help, nil
		}
		if help, ok := displayPowerHelp(name); ok {
			if err := e.checkWork(ctx, in.WorkID); err != nil {
				return nil, err
			}
			return help, nil
		}
	}
	if e.cfg.Peekaboo == nil {
		if in.Tool != "" || len(in.Arguments) != 0 {
			return nil, fault("backend_not_supported", "tool/arguments require the Peekaboo backend; native uses display_id")
		}
		o, err := e.Observe(ctx, in)
		if err != nil {
			return nil, err
		}
		out := ObserveMap(o)
		out["backend"] = "native"
		return out, nil
	}
	if err := e.checkWork(ctx, in.WorkID); err != nil {
		return nil, err
	}
	if in.DisplayID != 0 {
		return nil, fault("invalid_arguments", "Peekaboo uses tool=see arguments.screen_index or an exact window_id, not native display_id")
	}
	tool := in.Tool
	if tool == "" {
		tool = "see"
		if len(in.Arguments) == 0 {
			// Preserve the original no-argument desktop screenshot contract.
			// Do not infer a frontmost app or silently change targets after a
			// refusal. Semantic observation uses explicit tool=see + a target.
			in.Arguments = map[string]any{"mode": "screen", "no_elements": true}
		}
	}
	if tool == "help" {
		name, _ := in.Arguments["tool"].(string)
		return e.cfg.Peekaboo.Help(name)
	}
	spec, ok := peekSpecs()[tool]
	if !ok || !spec.ReadOnly {
		return nil, fault("desktop_write_requires_act", "use computer_act with an operation_id for desktop mutations")
	}
	if _, err := peekArgs(tool, in.Arguments); err != nil {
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
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	return e.peekCapture(ctx, in.WorkID, tool, in.Arguments, s, gate)
}
func (e *Engine) peekCapture(ctx context.Context, work, tool string, args map[string]any, s desktopState, gate *os.File) (map[string]any, error) {
	out, err := e.cfg.Peekaboo.Call(ctx, tool, args, gate, "")
	if err != nil {
		return nil, err
	}
	out["work_id"] = work
	out["successful"] = peekSucceeded(out)
	if !peekSucceeded(out) {
		out["state"] = "observation_failed"
		raw, _ := out["backend_result"].(map[string]any)
		out["error"] = raw["error"]
		if out["error"] == nil {
			out["error"] = &Fault{Code: "peekaboo_observation_failed", Message: "Peekaboo did not confirm the observation"}
		}
		out["_tool_error"] = true
		return out, nil
	}
	// Status/inventories are not a visual authorization to type into an app.
	if tool != "see" {
		out["state"] = "read_complete"
		out["next_step"] = "Use tool=see on the selected app/window to obtain an observation_id before computer_act"
		return out, nil
	}
	id, err := randomID("obs_")
	if err != nil {
		return nil, err
	}
	raw := out["backend_result"].(map[string]any)
	data, _ := raw["data"].(map[string]any)
	snapshot, _ := data["snapshot_id"].(string)
	target := peekTarget(args)
	// Pin the resolved window even when the caller selected only an application.
	// CLI window focus uses explicit IDs; its legacy snapshot resolver does not
	// accept the ps1 receipts produced by this installed CLI's see pipeline.
	coordinate, _ := data["coordinate_context"].(map[string]any)
	window, _ := coordinate["window"].(map[string]any)
	if windowID, ok := window["window_id"].(float64); ok && finite(windowID) && windowID > 0 {
		if expected, exists := target["window_id"]; exists && hash(expected) != hash(windowID) {
			return nil, fault("target_changed", "capture returned a different window; no observation was published")
		}
		target["window_id"] = windowID
		delete(target, "window_title")
	}
	o := peekObservation{ID: id, WorkID: work, Namespace: e.cfg.Namespace, Backend: "peekaboo", Generation: s.Generation, CapturedAtMS: e.nowMS(), Snapshot: snapshot, Target: target}
	if err = writeJSON(e.observationPath(work), o); err != nil {
		return nil, err
	}
	out["observation_id"] = id
	out["captured_at_ms"] = o.CapturedAtMS
	out["generation"] = s.Generation
	out["paused"] = e.paused()
	out["coordinate_contract"] = "Use data.ui_elements IDs with computer_act tool=click arguments.on. The saved Peekaboo snapshot and selected app/window are injected automatically. Raw at/from/to coordinates retain Peekaboo's logical-coordinate contract, not native image pixels."
	return out, nil
}

func (e *Engine) ActResult(ctx context.Context, in ActInput) (map[string]any, error) {
	if in.Tool == "prepare_desktop" || in.Tool == "release_desktop" {
		return e.displayAct(ctx, in)
	}
	if e.cfg.Peekaboo == nil {
		if in.Tool != "" || len(in.Arguments) != 0 {
			return nil, fault("backend_not_supported", "tool/arguments require Peekaboo; native uses actions")
		}
		r, err := e.Act(ctx, in)
		if err != nil && r.State == "" {
			return nil, err
		}
		out := ResultMap(r)
		out["backend"] = "native"
		if err != nil {
			out["error"] = AsFault(err)
		}
		return out, nil
	}
	if in.Mode == "release" {
		if in.Tool != "" || len(in.Arguments) != 0 {
			return nil, fault("invalid_release", "release has no tool arguments")
		}
		r, err := e.Act(ctx, in)
		if err != nil && r.State == "" {
			return nil, err
		}
		out := ResultMap(r)
		out["backend"] = "peekaboo"
		return out, err
	}
	if err := e.checkWork(ctx, in.WorkID); err != nil {
		return nil, err
	}
	if err := requireID(in.OperationID); err != nil {
		return nil, err
	}
	if err := requireID(in.ObservationID); err != nil {
		return nil, err
	}
	if in.Mode != "" && in.Mode != "actions" {
		return nil, fault("invalid_mode", "mode must be actions or release")
	}
	if len(in.Actions) > 0 {
		return nil, fault("peekaboo_arguments_required", "Peekaboo uses one tool plus arguments per call; native actions require backend=native explicitly")
	}
	spec, ok := peekSpecs()[in.Tool]
	if !ok || spec.ReadOnly {
		return nil, fault("invalid_desktop_tool", "choose a mutating Peekaboo tool; computer_observe tool=help lists its arguments")
	}
	args := cloneArguments(in.Arguments)
	if _, err := peekArgs(in.Tool, args); err != nil {
		return nil, err
	}
	gate, err := takeGate(e.cfg.Directory)
	if err != nil {
		return nil, err
	}
	defer gate.Close()
	fp := hash([]any{"peekaboo-v1", in})
	var prior peekOperation
	err = readJSON(e.operationPath(in.OperationID), &prior)
	if err == nil {
		if prior.Fingerprint != fp {
			return nil, fault("operation_conflict", "operation_id already belongs to different arguments or backend")
		}
		if prior.Status != "done" {
			return map[string]any{"backend": "peekaboo", "state": "unknown", "replayed": true, "operation_id": in.OperationID, "successful": false, "error": "Unfinished intent; input may already have happened. Do not replay with a new ID."}, nil
		}
		out := cloneArguments(prior.Result)
		out["replayed"] = true
		out["screenshot_not_replayed"] = true
		out["note"] = "Recorded outcome only; use computer_observe for current UI. No input was repeated."
		return out, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err = e.operationCapacity(); err != nil {
		return nil, err
	}
	if e.paused() {
		return nil, fault("desktop_paused", "operator paused desktop input; no automatic resume")
	}
	s, err := e.state()
	if err != nil {
		return nil, err
	}
	if s.Owner != "" && s.Owner != e.owner(in.WorkID) && s.UntilMS > e.nowMS() {
		return nil, fault("desktop_owned", "another work owns the shared desktop")
	}
	var o peekObservation
	if err = readJSON(e.observationPath(in.WorkID), &o); err != nil {
		return nil, fault("observation_required", "obtain a fresh Peekaboo observation")
	}
	age := e.nowMS() - o.CapturedAtMS
	if o.ID != in.ObservationID || o.Backend != "peekaboo" || o.WorkID != in.WorkID || o.Namespace != e.cfg.Namespace || o.Generation != s.Generation || age < 0 || age > ObservationTTL.Milliseconds() {
		return nil, fault("observation_stale", "observation is stale, superseded or belongs to another backend")
	}
	for k, v := range o.Target {
		if supplied, ok := args[k]; ok && hash(supplied) != hash(v) {
			return nil, fault("target_changed", "observe the new target before acting")
		}
		if _, supported := spec.Fields[k]; supported {
			args[k] = v
		}
	}
	if _, supported := spec.Fields["snapshot"]; supported {
		if supplied, ok := args["snapshot"]; ok && supplied != o.Snapshot {
			return nil, fault("snapshot_mismatch", "use the snapshot associated with observation_id")
		}
		if o.Snapshot != "" {
			args["snapshot"] = o.Snapshot
		}
	}
	if _, on := args["on"]; on && o.Snapshot == "" {
		return nil, fault("snapshot_required", "this observation has no reusable element map; observe with element detection")
	}
	if _, err = peekArgs(in.Tool, args); err != nil {
		return nil, err
	}
	record := peekOperation{Fingerprint: fp, Kind: "peekaboo", Status: "pending", CreatedAtMS: e.nowMS()}
	if err = writeJSON(e.operationPath(in.OperationID), record); err != nil {
		return nil, err
	}
	s.Generation++
	s.Owner = e.owner(in.WorkID)
	s.UntilMS = e.nowMS() + LeaseTTL.Milliseconds()
	if err = e.saveState(s); err != nil {
		return nil, fault("outcome_unknown", "intent saved; inspect before any retry")
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	out, callErr := e.cfg.Peekaboo.Call(ctx, in.Tool, args, gate, e.stopPath())
	if out == nil {
		out = map[string]any{"backend": "peekaboo", "tool": in.Tool}
	}
	out["work_id"] = in.WorkID
	out["operation_id"] = in.OperationID
	out["replayed"] = false
	// Upstream success is retained but never equated to verified business effect.
	out["application_effect_verified"] = false
	out["successful"] = false
	switch {
	case callErr != nil:
		out["state"] = "unknown"
		out["error"] = AsFault(callErr)
	case !peekSucceeded(out):
		out["state"] = "backend_reported_failure"
		out["retry_safe"] = false
	default:
		out["state"] = "backend_completed"
	}
	// Keep no typed text, screenshot, or raw backend echo in the dedupe journal.
	record.Status = "done"
	record.Result = map[string]any{"backend": "peekaboo", "tool": in.Tool, "operation_id": in.OperationID, "work_id": in.WorkID, "state": out["state"], "application_effect_verified": false, "successful": false}
	if err = writeJSON(e.operationPath(in.OperationID), record); err != nil {
		return nil, fault("outcome_unknown", "input may have occurred; final journal write failed")
	}
	if ctx.Err() == nil {
		after, captureErr := e.peekCapture(ctx, in.WorkID, "see", o.Target, s, gate)
		if captureErr == nil {
			if img, ok := after["_image"]; ok {
				out["_image"] = img
				out["mime_type"] = after["mime_type"]
				delete(after, "_image")
			}
			out["observation"] = after
		} else {
			out["observation_error"] = AsFault(captureErr)
		}
	}
	return out, nil
}

// Raw arguments are JSON values, bounded separately from text in native actions.
func validatePeekInput(tool string, args map[string]any) error {
	if len(tool) > 40 {
		return fault("invalid_desktop_tool", "tool name is too long")
	}
	data, err := json.Marshal(args)
	if err != nil || len(data) > 32<<10 {
		return fault("input_too_large", "Peekaboo arguments exceed 32 KiB")
	}
	return nil
}
