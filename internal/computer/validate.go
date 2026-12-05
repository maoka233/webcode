package computer

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"strings"
	"unicode/utf8"
)

// DecodeStrict rejects unknown keys, oversized input, trailing JSON and invalid
// UTF-8, keeping the direct CLI path as strict as the MCP schema path.
func DecodeStrict(r io.Reader, dst any) error {
	b, err := io.ReadAll(io.LimitReader(r, 64*1024+1))
	if err != nil {
		return err
	}
	if len(b) > 64*1024 {
		return fault("input_too_large", "JSON request exceeds 64 KiB")
	}
	if !utf8.Valid(b) {
		return fault("invalid_utf8", "input must be UTF-8")
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err = d.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err = d.Decode(&trailing); err != io.EOF {
		return fault("invalid_json", "expected exactly one JSON object")
	}
	return nil
}

func validateActions(actions []Action) error {
	if len(actions) < 1 || len(actions) > MaxActions {
		return fault("invalid_actions", "actions must contain 1-10 items")
	}
	totalText, totalWait := 0, 0
	for i, a := range actions {
		bad := func(msg string) error { return fault("invalid_action", fmt.Sprintf("action %d: %s", i, msg)) }
		for _, v := range []*float64{a.X, a.Y, a.ToX, a.ToY} {
			if v != nil && (!finite(*v) || *v < 0 || *v > 32768) {
				return bad("coordinates must be finite image pixels")
			}
		}
		spatial := a.Type == "click" || a.Type == "long_press" || a.Type == "move" || a.Type == "drag" || a.Type == "scroll"
		if spatial {
			if a.X == nil || a.Y == nil {
				return bad("x and y are required")
			}
		} else if a.X != nil || a.Y != nil {
			return bad("coordinates are not used by this action")
		}
		if a.Type == "drag" {
			if a.ToX == nil || a.ToY == nil {
				return bad("drag requires to_x and to_y")
			}
		} else if a.ToX != nil || a.ToY != nil {
			return bad("only drag accepts a destination")
		}
		if a.Text != "" && a.Type != "type" {
			return bad("text is only allowed for type")
		}
		if a.Key != "" && a.Type != "key" {
			return bad("key is only allowed for key")
		}
		if a.Button != "" && a.Type != "click" && a.Type != "long_press" && a.Type != "drag" {
			return bad("button is not used by this action")
		}
		if a.ClickCount != 0 && a.Type != "click" {
			return bad("click_count is only allowed for click")
		}
		if (a.DeltaX != 0 || a.DeltaY != 0) && a.Type != "scroll" {
			return bad("deltas are only allowed for scroll")
		}
		if a.WaitMS != 0 && a.Type != "wait" {
			return bad("wait_ms is only allowed for wait")
		}
		if a.DurationMS != 0 && a.Type != "drag" {
			return bad("duration_ms is only allowed for drag")
		}
		if len(a.Modifiers) > 0 && a.Type != "key" && a.Type != "click" {
			return bad("modifiers are only allowed for key or click")
		}
		seen := map[string]bool{}
		for _, m := range a.Modifiers {
			if seen[m] {
				return bad("duplicate modifier")
			}
			seen[m] = true
			switch m {
			case "command", "control", "shift", "option":
			default:
				return bad("unknown modifier")
			}
		}
		if a.HoldMS != nil && a.Type != "long_press" {
			return bad("hold_ms is only allowed for long_press")
		}
		switch a.Type {
		case "long_press":
			if len(actions) != 1 {
				return bad("long_press must be the only action")
			}
			if a.Button != "" && a.Button != "left" && a.Button != "right" && a.Button != "middle" {
				return bad("long_press button must be left, right or middle")
			}
			if mouseHoldMS(a) < 1 || mouseHoldMS(a) > MaxMouseHoldMS {
				return bad("hold_ms must be an integer from 1 to 60000")
			}
		case "click":
			if a.Button != "" && a.Button != "left" && a.Button != "right" {
				return bad("button must be left or right")
			}
			if a.ClickCount < 0 || a.ClickCount > 2 {
				return bad("click_count must be 1 or 2")
			}
		case "move":
		case "drag":
			if a.Button != "" && a.Button != "left" {
				return bad("only left-button drag is supported")
			}
			if a.DurationMS < 0 || a.DurationMS > 1000 {
				return bad("drag duration must be 0-1000 ms")
			}
			totalWait += 1000
		case "type":
			if a.Text == "" || !utf8.ValidString(a.Text) || strings.ContainsRune(a.Text, 0) {
				return bad("type requires nonempty UTF-8 without NUL")
			}
			totalText += len(a.Text)
			if totalText > MaxTextBytes {
				return bad("batch text exceeds 8192 UTF-8 bytes")
			}
		case "key":
			if _, ok := keyCodes[a.Key]; !ok {
				return bad("unknown key; use a named key or lowercase ASCII key")
			}
		case "scroll":
			if a.DeltaX == 0 && a.DeltaY == 0 {
				return bad("at least one scroll delta is required")
			}
			if a.DeltaX < -4096 || a.DeltaX > 4096 || a.DeltaY < -4096 || a.DeltaY > 4096 {
				return bad("scroll delta exceeds 4096 pixels")
			}
		case "wait":
			if a.WaitMS < 1 || a.WaitMS > 2000 {
				return bad("wait_ms must be 1-2000")
			}
			totalWait += a.WaitMS
		default:
			return bad("unknown action type")
		}
	}
	if totalWait > 5000 {
		return fault("invalid_actions", "total drag/wait budget exceeds 5000 ms")
	}
	return nil
}

// macOS ANSI virtual keycodes. Unicode text is emitted separately and never
// interpreted as AppleScript, a shell command, or a keyboard shortcut.
var keyCodes = map[string]uint16{
	"a": 0, "s": 1, "d": 2, "f": 3, "h": 4, "g": 5, "z": 6, "x": 7, "c": 8, "v": 9, "b": 11,
	"q": 12, "w": 13, "e": 14, "r": 15, "y": 16, "t": 17, "1": 18, "2": 19, "3": 20, "4": 21,
	"6": 22, "5": 23, "=": 24, "9": 25, "7": 26, "-": 27, "8": 28, "0": 29,
	"]": 30, "o": 31, "u": 32, "[": 33, "i": 34, "p": 35, "enter": 36, "return": 36, "l": 37,
	"j": 38, "'": 39, "k": 40, ";": 41, "\\": 42, ",": 43, "/": 44, "n": 45, "m": 46, ".": 47,
	"tab": 48, "space": 49, "`": 50, "backspace": 51, "escape": 53, "delete": 117,
	"home": 115, "end": 119, "pageup": 116, "pagedown": 121, "left": 123, "right": 124, "down": 125, "up": 126,
	"f1": 122, "f2": 120, "f3": 99, "f4": 118, "f5": 96, "f6": 97, "f7": 98, "f8": 100, "f9": 101, "f10": 109, "f11": 103, "f12": 111,
}

func mapActions(actions []Action, f Frame) ([]Action, error) {
	if f.Width <= 0 || f.Height <= 0 {
		return nil, fault("invalid_image", "image dimensions are missing")
	}
	out := make([]Action, len(actions))
	for i, a := range actions {
		out[i] = a
		// Never mutate caller pointers; retries must hash the original image coordinates.
		for _, pair := range []struct {
			src            *float64
			dst            **float64
			limit          int
			origin, extent float64
		}{
			{a.X, &out[i].X, f.Width, f.Desktop.Display.X, f.Desktop.Display.Width},
			{a.Y, &out[i].Y, f.Height, f.Desktop.Display.Y, f.Desktop.Display.Height},
			{a.ToX, &out[i].ToX, f.Width, f.Desktop.Display.X, f.Desktop.Display.Width},
			{a.ToY, &out[i].ToY, f.Height, f.Desktop.Display.Y, f.Desktop.Display.Height},
		} {
			if pair.src == nil {
				continue
			}
			if *pair.src < 0 || *pair.src >= float64(pair.limit) {
				return nil, fault("coordinate_out_of_bounds", "coordinate lies outside its observed image")
			}
			v := pair.origin + *pair.src*pair.extent/float64(pair.limit)
			*pair.dst = &v
		}
	}
	return out, nil
}
func validateFrame(f Frame) error {
	if err := validDesktop(f.Desktop); err != nil {
		return err
	}
	if !f.Desktop.ScreenAllowed {
		return fault("screen_permission_required", "grant screen recording permission to the native helper")
	}
	if len(f.Image) == 0 || len(f.Image) > MaxImageBytes {
		return fault("invalid_image", "screenshot must contain 1 byte to 2 MiB")
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(f.Image))
	if err != nil {
		return fault("invalid_image", "screenshot is not a decodable PNG/JPEG")
	}
	if f.MIME != "image/"+format || cfg.Width != f.Width || cfg.Height != f.Height || f.Width <= 0 || f.Height <= 0 || f.Width > 1600 || f.Height > 3200 {
		return fault("invalid_image", "screenshot metadata or bounds do not match image")
	}
	return nil
}
