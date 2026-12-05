package computer

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

func holdInt(v int) *int       { return &v }
func timedHold(ms *int) Action { return Action{Type: "long_press", X: f64(20), Y: f64(30), HoldMS: ms} }
func TestCustomMouseHoldValidationAndTimeout(t *testing.T) {
	for _, ms := range []*int{nil, holdInt(1), holdInt(1200), holdInt(5000), holdInt(60000)} {
		for _, button := range []string{"", "left", "right", "middle"} {
			a := timedHold(ms)
			a.Button = button
			if e := validateActions([]Action{a}); e != nil {
				t.Fatal(e)
			}
			in := ActInput{Backend: "native", Actions: []Action{a}}
			if ExtraMouseHoldTime(in) != time.Duration(mouseHoldMS(a))*time.Millisecond {
				t.Fatal("hold not budgeted")
			}
		}
	}
	for _, ms := range []int{-1, 0, 60001, 999999999} {
		a := timedHold(&ms)
		if validateActions([]Action{a}) == nil || ExtraMouseHoldTime(ActInput{Backend: "native", Actions: []Action{a}}) != 0 {
			t.Fatal("bad duration accepted", ms)
		}
	}
	changes := []func(*Action){func(a *Action) { a.Button = "side" }, func(a *Action) { a.X = nil }, func(a *Action) { a.ClickCount = 2 }, func(a *Action) { a.Modifiers = []string{"command"} }, func(a *Action) { a.Text = "secret" }, func(a *Action) { a.DurationMS = 12 }, func(a *Action) { a.ToX = f64(9) }, func(a *Action) { a.WaitMS = 12 }}
	for _, change := range changes {
		a := timedHold(holdInt(5000))
		change(&a)
		if validateActions([]Action{a}) == nil {
			t.Fatal("conflicting hold accepted", a)
		}
	}
	a := timedHold(nil)
	if validateActions([]Action{a, {Type: "wait", WaitMS: 1}}) == nil {
		t.Fatal("hold mixed with another action")
	}
	for _, kind := range []string{"click", "move", "drag", "type", "key", "scroll", "wait"} {
		a.Type = kind
		if a.HoldMS == nil {
			a.HoldMS = holdInt(1)
		}
		if validateActions([]Action{a}) == nil {
			t.Fatal("hold_ms accepted for", kind)
		}
	}
	for _, text := range []string{`{"type":"long_press","hold_ms":1.5}`, `{"type":"long_press","hold_ms":"5000"}`} {
		var a Action
		if json.Unmarshal([]byte(text), &a) == nil {
			t.Fatal("noninteger hold accepted")
		}
	}
	in := ActInput{Backend: "peekaboo", Actions: []Action{timedHold(holdInt(60000))}}
	if ExtraMouseHoldTime(in) != 0 {
		t.Fatal("implicit backend switch")
	}
	if nativeActionTimeout([]Action{timedHold(holdInt(60000))}) != 75*time.Second {
		t.Fatal("native timeout truncates hold")
	}
	if nativeActionTimeout([]Action{{Type: "wait", WaitMS: 10}}) != BatchTimeout {
		t.Fatal("ordinary timeout changed")
	}
}

type holdReceiptDriver struct {
	*testDriver
	interrupted bool
	allotted    time.Duration
}

func (d *holdReceiptDriver) Execute(ctx context.Context, expected Desktop, a []Action, g *os.File, pause string) (DispatchResult, error) {
	if deadline, ok := ctx.Deadline(); ok {
		d.allotted = time.Until(deadline)
	}
	r, e := d.testDriver.Execute(ctx, expected, a, g, pause)
	r.MouseHold = &MouseHoldReceipt{RequestedMS: mouseHoldMS(a[0]), ElapsedMS: float64(mouseHoldMS(a[0])), Released: true, Button: "left", Interrupted: d.interrupted}
	if d.interrupted {
		r.Completed = 0
		r.MouseHold.ElapsedMS = 300
		r.Error = &Fault{Code: "cancelled", Message: "cancelled after down, up posted"}
	}
	return r, e
}
func TestCustomHoldNativeMappingReceiptAndReplay(t *testing.T) {
	for _, interrupted := range []bool{false, true} {
		t.Run(map[bool]string{true: "cancelled", false: "completed"}[interrupted], func(t *testing.T) {
			e, d := fixture(t)
			driver := &holdReceiptDriver{testDriver: d, interrupted: interrupted}
			e.cfg.Driver = driver
			obs := observe(t, e, "work_hold")
			in := ActInput{Backend: "native", WorkID: obs.WorkID, OperationID: "hold-once", ObservationID: obs.ID, Actions: []Action{timedHold(holdInt(60000))}}
			r, err := e.Act(context.Background(), in)
			if interrupted {
				if err == nil || r.State != "partial" {
					t.Fatal(r, err)
				}
			} else if err != nil || r.State != "input_dispatched" {
				t.Fatal(r, err)
			}
			if r.MouseHold == nil || !r.MouseHold.Released || r.MouseHold.RequestedMS != 60000 {
				t.Fatal("receipt missing", r)
			}
			if driver.allotted < 74*time.Second {
				t.Fatal("old deadline applied", driver.allotted)
			}
			if *d.actions[0].X != -1152 || *d.actions[0].Y != 437.5 {
				t.Fatal("image coordinates not mapped", d.actions[0])
			}
			before := d.calls
			again, _ := e.Act(context.Background(), in)
			if !again.Replayed || d.calls != before || !reflect.DeepEqual(again.MouseHold, r.MouseHold) {
				t.Fatal("hold replayed or lost receipt")
			}
			in.Actions[0].HoldMS = holdInt(5000)
			_, err = e.Act(context.Background(), in)
			code(t, err, "operation_conflict")
		})
	}
}
func TestCustomHoldHelpAndNoPeekabooArgumentMasquerade(t *testing.T) {
	e, _, _, commands := peekFixture(t)
	help, err := e.ObserveResult(context.Background(), ObserveInput{WorkID: "work_help", Tool: "help", Arguments: map[string]any{"tool": "long_press"}})
	if err != nil || help["backend"] != "native" || help["max_hold_ms"] != 60000 || len(*commands) != 0 {
		t.Fatal(help, err)
	}
	_, err = peekArgs("click", map[string]any{"long_press": true, "hold_ms": 5000, "foreground": true, "at": "1,1"})
	if err == nil || !strings.Contains(err.Error(), "hold_ms") {
		t.Fatal("native parameter silently sent to stock CLI", err)
	}
}
