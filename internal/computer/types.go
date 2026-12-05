// Package computer is the optional desktop execution engine for webcode.
// It does not call a model, open a network listener, grant OS permissions or
// claim that dispatching an input event proves an application's business result.
package computer

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"regexp"
	"time"
)

const (
	MaxActions     = 10
	MaxImageBytes  = 2 << 20
	MaxTextBytes   = 8192
	MaxOperations  = 4096 // Hard stop; never evict deduplication records silently.
	ObservationTTL = 45 * time.Second
	LeaseTTL       = 90 * time.Second
	BatchTimeout   = 15 * time.Second
)

type Fault struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
}

func (f *Fault) Error() string         { return f.Code + ": " + f.Message }
func fault(code, message string) error { return &Fault{Code: code, Message: message} }
func AsFault(err error) *Fault {
	var f *Fault
	if errors.As(err, &f) {
		return f
	}
	return &Fault{Code: "computer_failed", Message: err.Error()}
}

// Display coordinates are Core Graphics global desktop points. Image pixels
// are local to this display, origin top-left. Display IDs, not indexes, are used.
type Display struct {
	ID          uint32  `json:"id"`
	X           float64 `json:"x"`
	Y           float64 `json:"y"`
	Width       float64 `json:"width"`
	Height      float64 `json:"height"`
	PixelWidth  int     `json:"pixel_width"`
	PixelHeight int     `json:"pixel_height"`
}
type Desktop struct {
	SessionID     string  `json:"session_id"`
	FrontPID      int     `json:"front_pid"`
	FrontApp      string  `json:"front_app"`
	Locked        bool    `json:"locked"`
	ScreenAllowed bool    `json:"screen_allowed"`
	InputAllowed  bool    `json:"input_allowed"`
	Display       Display `json:"display"`
}
type Frame struct {
	Desktop Desktop `json:"desktop"`
	Width   int     `json:"width"`
	Height  int     `json:"height"`
	MIME    string  `json:"mime_type"`
	Image   []byte  `json:"-"`
}
type Observation struct {
	ID           string `json:"observation_id"`
	WorkID       string `json:"work_id"`
	Namespace    string `json:"namespace"`
	Generation   uint64 `json:"generation"`
	CapturedAtMS int64  `json:"captured_at_ms"`
	Frame        Frame  `json:"frame"`
	Paused       bool   `json:"paused"`
	LeaseOwner   string `json:"lease_owner,omitempty"`
	LeaseUntilMS int64  `json:"lease_until_ms,omitempty"`
}
type ObserveInput struct {
	Backend   string         `json:"backend,omitempty" jsonschema:"Configured backend by default; peekaboo or native explicitly. No fallback on errors."`
	Tool      string         `json:"tool,omitempty" jsonschema:"Peekaboo operation; computer_observe tool=help returns exact arguments. Native uses display_id/actions instead."`
	Arguments map[string]any `json:"arguments,omitempty" jsonschema:"Peekaboo named arguments (not shell flags). See help for the selected tool."`

	WorkID    string `json:"work_id"`
	DisplayID uint32 `json:"display_id,omitempty" jsonschema:"Stable display ID; omit for the primary display"`
}

// Pointer coordinates are in the image returned by observation_id, NOT desktop
// pixels or points. Optional pointers distinguish a valid zero from omission.
type Action struct {
	Type       string   `json:"type" jsonschema:"click, long_press, move, drag, type, key, scroll, or wait"`
	X          *float64 `json:"x,omitempty"`
	Y          *float64 `json:"y,omitempty"`
	ToX        *float64 `json:"to_x,omitempty"`
	ToY        *float64 `json:"to_y,omitempty"`
	Button     string   `json:"button,omitempty"`
	ClickCount int      `json:"click_count,omitempty"`
	Text       string   `json:"text,omitempty"`
	Key        string   `json:"key,omitempty"`
	Modifiers  []string `json:"modifiers,omitempty"`
	DeltaX     int      `json:"delta_x,omitempty" jsonschema:"Scroll pixels; positive moves right"`
	DeltaY     int      `json:"delta_y,omitempty" jsonschema:"Scroll pixels; positive moves down"`
	WaitMS     int      `json:"wait_ms,omitempty"`
	DurationMS int      `json:"duration_ms,omitempty"`
	HoldMS     *int     `json:"hold_ms,omitempty" jsonschema:"Native long_press only: integer milliseconds 1-60000; omitted defaults to 1200; one standalone action"`
}
type ActInput struct {
	Backend   string         `json:"backend,omitempty" jsonschema:"Configured backend by default; peekaboo or native explicitly. No fallback on errors."`
	Tool      string         `json:"tool,omitempty" jsonschema:"Peekaboo operation; computer_observe tool=help returns exact arguments. Native uses display_id/actions instead."`
	Arguments map[string]any `json:"arguments,omitempty" jsonschema:"Peekaboo named arguments (not shell flags). See help for the selected tool."`

	WorkID        string   `json:"work_id"`
	OperationID   string   `json:"operation_id" jsonschema:"Stable retry ID; never change it to retry an uncertain action"`
	ObservationID string   `json:"observation_id,omitempty" jsonschema:"Required for actions; must be the latest observation for this work"`
	Mode          string   `json:"mode,omitempty" jsonschema:"actions (default) or release; release has no input actions"`
	Actions       []Action `json:"actions,omitempty" jsonschema:"1-10 actions; validate all before dispatch, then return a fresh screenshot"`
}

// DispatchResult counts fully dispatched actions, never application success.
type DispatchResult struct {
	MouseHold *MouseHoldReceipt `json:"mouse_hold,omitempty"`
	Completed int               `json:"completed"`
	Error     *Fault            `json:"error,omitempty"`
}
type Result struct {
	MouseHold                 *MouseHoldReceipt `json:"mouse_hold,omitempty"`
	OperationID               string            `json:"operation_id"`
	State                     string            `json:"state"` // input_dispatched, released, partial, cancelled, unknown
	ActionsDispatched         int               `json:"actions_dispatched"`
	ApplicationEffectVerified bool              `json:"application_effect_verified"`
	Replayed                  bool              `json:"replayed"`
	ScreenshotNotReplayed     bool              `json:"screenshot_not_replayed,omitempty"`
	Observation               *Observation      `json:"observation,omitempty"`
	Error                     *Fault            `json:"error,omitempty"`
}

type Driver interface {
	Inspect(context.Context, uint32) (Desktop, error)
	Capture(context.Context, uint32) (Frame, error)
	// gate is inherited by subprocess drivers so a parent crash cannot release
	// the desktop lock while the native helper is still running.
	Execute(context.Context, Desktop, []Action, *os.File, string) (DispatchResult, error)
}
type Config struct {
	Directory    string // SAME canonical private directory for all nodes of one OS user.
	Namespace    string // Stable node/instance identity; never a ChatGPT conversation ID.
	Peekaboo     *Peekaboo
	Driver       Driver
	Power        DisplayPower // Optional explicit wake support; never used by passive captures.
	ValidateWork func(context.Context, string) error
	Clock        func() time.Time
}
type Engine struct{ cfg Config }

var idPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,160}$`)

func requireID(id string) error {
	if !idPattern.MatchString(id) {
		return fault("invalid_id", "explicit IDs must contain 1-160 letters, digits, or . _ : -")
	}
	return nil
}
func randomID(prefix string) (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(b), nil
}
func hash(value any) string {
	b, err := json.Marshal(value)
	if err != nil {
		panic(err)
	} // All callers prevalidate finite numbers.
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}
func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }
func validDesktop(d Desktop) error {
	x := d.Display
	if d.Locked || d.SessionID == "" || d.FrontPID <= 0 {
		return fault("desktop_unavailable", "the interactive login desktop is locked or unavailable")
	}
	if x.ID == 0 || !finite(x.X) || !finite(x.Y) || !finite(x.Width) || !finite(x.Height) || x.Width <= 0 || x.Height <= 0 || x.Width > 32768 || x.Height > 32768 || x.PixelWidth <= 0 || x.PixelHeight <= 0 {
		return fault("invalid_display", "invalid or missing native display geometry")
	}
	return nil
}
func sameDesktop(a, b Desktop) bool {
	return a.SessionID == b.SessionID && a.FrontPID == b.FrontPID && a.Display == b.Display && !b.Locked
}
func (e *Engine) checkWork(ctx context.Context, work string) error {
	if err := requireID(work); err != nil {
		return err
	}
	return e.cfg.ValidateWork(ctx, work)
}
func formatError(code string, err error) error { return fault(code, fmt.Sprint(err)) }
