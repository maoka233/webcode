package computer

import "time"

const DefaultMouseHoldMS = 1200
const MaxMouseHoldMS = 60000

// Long presses are single, explicitly native actions. They never reinterpret a
// Peekaboo observation or silently switch a failed Peekaboo click to native input.
func mouseHoldMS(a Action) int {
	if a.HoldMS == nil {
		return DefaultMouseHoldMS
	}
	return *a.HoldMS
}

// ExtraMouseHoldTime lets the native process and gateway budget the stationary
// hold separately from ordinary RPC overhead. Malformed requests never buy time.
func ExtraMouseHoldTime(in ActInput) time.Duration {
	if in.Backend != "native" || in.Tool != "" || len(in.Arguments) != 0 || (in.Mode != "" && in.Mode != "actions") || len(in.Actions) != 1 || in.Actions[0].Type != "long_press" {
		return 0
	}
	if validateActions(in.Actions) != nil {
		return 0
	}
	return time.Duration(mouseHoldMS(in.Actions[0])) * time.Millisecond
}
func nativeActionTimeout(actions []Action) time.Duration {
	return BatchTimeout + ExtraMouseHoldTime(ActInput{Backend: "native", Actions: actions})
}

type MouseHoldReceipt struct {
	RequestedMS int     `json:"requested_ms"`
	ElapsedMS   float64 `json:"elapsed_ms"`
	Button      string  `json:"button"`
	Released    bool    `json:"released"`
	Interrupted bool    `json:"interrupted"`
}

func longPressHelp(name string) (map[string]any, bool) {
	if name != "long_press" {
		return nil, false
	}
	return map[string]any{
		"backend": "native", "tool": "long_press", "input_executor": "webcode-native-helper",
		"default_hold_ms": DefaultMouseHoldMS, "max_hold_ms": MaxMouseHoldMS,
		"observe": map[string]any{"backend": "native", "note": "Use a fresh native screenshot of the already-focused target; x/y are that screenshot's pixels, NOT Peekaboo window-relative coordinates."},
		"act":     map[string]any{"backend": "native", "actions": []any{map[string]any{"type": "long_press", "x": 100, "y": 100, "hold_ms": 5000, "button": "left"}}},
		"note":    "One mouse-down, stationary wait, one mouse-up. hold_ms is an integer 1..60000; omit for 1200. left/right/middle supported. Send as the only action. This explicit native extension does not modify Peekaboo's fixed 1.2s long_press flag. Cancellation, local pause and owner disconnection release in the helper; a killed helper or power loss cannot provide a release receipt. Never replay an uncertain operation with a new operation_id.",
	}, true
}
