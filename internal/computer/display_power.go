package computer

// Display preparation is an explicit computer_act mutation. Observations never
// wake the screen, acquire assertions, change lock policy, or type a password.
import (
	"context"
	"errors"
	"os"
	"time"
)

const DefaultDisplayHoldSeconds = 300
const MaxDisplayHoldSeconds = 900

type DisplayPower interface {
	Inspect(context.Context) (Desktop, error)
	Hold(context.Context, string, int) (int64, error)
	Release(string) error
	ActiveUntil(string) int64
}

func displayPowerHelp(tool string) (map[string]any, bool) {
	switch tool {
	case "prepare_desktop":
		return map[string]any{"tool": tool, "via": "computer_act", "arguments": map[string]any{"hold_seconds": "integer, default 300, range 1..900"}, "observation_required": false, "note": "Wake an already logged-in, unlocked desktop and hold display/idle sleep temporarily; capture through the configured backend. Never unlocks or changes security settings. Renew with a new operation_id before expiry; retries of the same ID never wake twice."}, true
	case "release_desktop":
		return map[string]any{"tool": tool, "via": "computer_act", "arguments": map[string]any{}, "observation_required": false, "note": "Release only this work's display hold and desktop lease; does not force sleep or affect another work's hold."}, true
	case "display_status":
		return map[string]any{"tool": tool, "via": "computer_observe", "arguments": map[string]any{}, "note": "Read native login/lock metadata and this running host's bounded display hold. Does not wake, unlock, or capture. Permissions of the screenshot backend must be checked separately."}, true
	}
	return nil, false
}

func displayHoldSeconds(in ActInput) (int, error) {
	if in.Mode != "" && in.Mode != "actions" {
		return 0, fault("invalid_display_action", "display preparation uses tool, not mode")
	}
	if in.ObservationID != "" || len(in.Actions) > 0 {
		return 0, fault("invalid_display_action", "display preparation takes no observation or input actions")
	}
	if in.Tool == "release_desktop" {
		if len(in.Arguments) > 0 {
			return 0, fault("invalid_display_action", "release_desktop takes no arguments")
		}
		return 0, nil
	}
	if in.Tool != "prepare_desktop" {
		return 0, fault("invalid_display_action", "unsupported display operation")
	}
	seconds := DefaultDisplayHoldSeconds
	for key, value := range in.Arguments {
		if key != "hold_seconds" {
			return 0, fault("invalid_display_action", "only hold_seconds is supported")
		}
		// JSON transports decode numbers as float64; direct Go callers may use int.
		switch v := value.(type) {
		case int:
			seconds = v
		case float64:
			if !finite(v) || v < 1 || v > MaxDisplayHoldSeconds || v != float64(int(v)) {
				return 0, fault("invalid_display_hold", "hold_seconds must be an integer from 1 to 900")
			}
			seconds = int(v)
		default:
			return 0, fault("invalid_display_hold", "hold_seconds must be an integer from 1 to 900")
		}
	}
	if seconds < 1 || seconds > MaxDisplayHoldSeconds {
		return 0, fault("invalid_display_hold", "hold_seconds must be an integer from 1 to 900")
	}
	return seconds, nil
}

func (e *Engine) displayStatus(ctx context.Context, in ObserveInput) (map[string]any, error) {
	if err := e.checkWork(ctx, in.WorkID); err != nil {
		return nil, err
	}
	if len(in.Arguments) > 0 || in.DisplayID != 0 {
		return nil, fault("invalid_display_action", "display_status takes no arguments")
	}
	if e.cfg.Power == nil {
		return nil, fault("display_power_unavailable", "native display power support is not configured")
	}
	d, err := e.cfg.Power.Inspect(ctx)
	if err != nil {
		return nil, err
	}
	until := e.cfg.Power.ActiveUntil(e.owner(in.WorkID))
	return map[string]any{"tool": "display_status", "work_id": in.WorkID, "locked": d.Locked, "session_id": d.SessionID, "display_id": d.Display.ID, "hold_active": until > e.nowMS(), "hold_until_ms": until, "observed_at_ms": e.nowMS(), "source": "native_session_and_current_host_hold", "screen_power_verified": false, "note": "Unlocked metadata is not proof of a usable screenshot. No power or lock settings were changed."}, nil
}

func (e *Engine) displayAct(ctx context.Context, in ActInput) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	if err := e.checkWork(ctx, in.WorkID); err != nil {
		return nil, err
	}
	if err := requireID(in.OperationID); err != nil {
		return nil, err
	}
	seconds, err := displayHoldSeconds(in)
	if err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	if e.cfg.Power == nil {
		return nil, fault("display_power_unavailable", "native display power support is not configured")
	}
	gate, err := takeGate(e.cfg.Directory)
	if err != nil {
		return nil, err
	}
	defer gate.Close()
	fp := hash([]any{"display-power-v1", in})
	path := e.operationPath(in.OperationID)
	var prior peekOperation
	if err = readJSON(path, &prior); err == nil {
		if prior.Fingerprint != fp {
			return nil, fault("operation_conflict", "operation_id already belongs to another operation")
		}
		if prior.Status != "done" {
			return nil, fault("outcome_unknown", "previous display intent was not finalized; inspect display_status rather than replaying")
		}
		out := cloneArguments(prior.Result)
		out["replayed"] = true
		out["screenshot_not_replayed"] = true
		out["result_is_historical"] = true
		out["current_hold_until_ms"] = e.cfg.Power.ActiveUntil(e.owner(in.WorkID))
		return out, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err = e.operationCapacity(); err != nil {
		return nil, err
	}
	s, err := e.state()
	if err != nil {
		return nil, err
	}
	owner := e.owner(in.WorkID)
	if in.Tool == "prepare_desktop" {
		if e.paused() {
			return nil, fault("desktop_paused", "operator paused computer use; display will not be woken")
		}
		if s.Owner != "" && s.Owner != owner && s.UntilMS > e.nowMS() {
			return nil, fault("desktop_owned", "another work owns this desktop")
		}
		d, err := e.cfg.Power.Inspect(ctx)
		if err != nil {
			return nil, err
		}
		if d.Locked || d.SessionID == "" {
			return nil, fault("desktop_locked", "Unlock this login session once before unattended use. Display wake cannot unlock macOS; no input or password was sent.")
		}
	}
	record := peekOperation{Fingerprint: fp, Kind: "display_power", Status: "pending", CreatedAtMS: e.nowMS()}
	if err = writeJSON(path, record); err != nil {
		return nil, err
	}
	out := map[string]any{"tool": in.Tool, "work_id": in.WorkID, "operation_id": in.OperationID, "successful": false, "replayed": false, "input_events_sent": 0, "security_settings_changed": false, "unlocked_by_tool": false}
	if in.Tool == "release_desktop" {
		err = e.cfg.Power.Release(owner)
		if err == nil && s.Owner == owner {
			s.Owner = ""
			s.UntilMS = 0
			s.Generation++
			err = e.saveState(s)
		}
		if err == nil {
			out["state"] = "released"
			out["successful"] = true
		}
	} else {
		var until int64
		until, err = e.cfg.Power.Hold(ctx, owner, seconds)
		if err == nil {
			out["hold_seconds"] = seconds
			out["hold_until_ms"] = until
			out["state"] = "wake_requested"
			s.Generation++
			s.Owner = owner
			s.UntilMS = e.nowMS() + LeaseTTL.Milliseconds()
			err = e.saveState(s)
			if err == nil {
				// Wake takes time on physical displays. Only captures are retried here;
				// the wake request and any application input are never replayed.
				for attempt := 0; attempt < 3; attempt++ {
					select {
					case <-ctx.Done():
						err = ctx.Err()
					case <-time.After(200 * time.Millisecond):
					}
					if err != nil || e.paused() {
						if err == nil {
							err = fault("desktop_paused", "operator paused during desktop preparation")
						}
						break
					}
					var capture map[string]any
					if e.cfg.Peekaboo != nil {
						capture, err = e.peekCapture(ctx, in.WorkID, "see", map[string]any{"mode": "screen", "no_elements": true}, s, gate)
					} else {
						var observation *Observation
						observation, err = e.capture(ctx, in.WorkID, 0, s)
						if err == nil {
							capture = ObserveMap(observation)
							capture["successful"] = true
						}
					}
					if err == nil && capture["successful"] == true {
						if image, ok := capture["_image"]; ok {
							out["_image"] = image
							out["mime_type"] = capture["mime_type"]
							delete(capture, "_image")
						}
						out["observation"] = capture
						out["state"] = "desktop_ready"
						out["successful"] = true
						break
					}
					// Explicit lock/permission/backend refusals are not retried.
					if err != nil || (capture != nil && capture["error"] != nil) {
						if err == nil {
							out["observation_error"] = capture["error"]
							err = fault("desktop_not_ready", "display wake was requested but screenshot backend refused; inspect observation_error")
						}
						break
					}
				}
			}
		}
		if out["successful"] != true {
			releaseErr := e.cfg.Power.Release(owner)
			out["hold_released"] = releaseErr == nil
			if releaseErr != nil {
				out["release_error"] = AsFault(releaseErr)
			}
			if s.Owner == owner {
				s.Owner = ""
				s.UntilMS = 0
				if stateErr := e.saveState(s); stateErr != nil {
					out["lease_release_error"] = AsFault(stateErr)
				}
			}
			if err == nil {
				err = fault("desktop_not_ready", "display wake did not produce a confirmed screenshot")
			}
		}
	}
	if err != nil {
		out["state"] = "failed"
		out["error"] = AsFault(err)
		out["_tool_error"] = true
	}
	record.Status = "done"
	record.Result = cloneArguments(out)
	delete(record.Result, "_image")
	delete(record.Result, "observation")
	if err = writeJSON(path, record); err != nil {
		return out, fault("outcome_unknown", "display action occurred but result was not persisted; bounded hold still expires")
	}
	return out, nil
}
