package computer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

type fakeDisplayPower struct {
	desktop             Desktop
	holds, releases     int
	until               int64
	holdErr, releaseErr error
}

func (p *fakeDisplayPower) Inspect(context.Context) (Desktop, error) { return p.desktop, nil }
func (p *fakeDisplayPower) Hold(_ context.Context, _ string, seconds int) (int64, error) {
	p.holds++
	if p.holdErr != nil {
		return 0, p.holdErr
	}
	p.until = time.Now().Add(time.Duration(seconds) * time.Second).UnixMilli()
	return p.until, nil
}
func (p *fakeDisplayPower) Release(string) error {
	p.releases++
	if p.releaseErr == nil {
		p.until = 0
	}
	return p.releaseErr
}
func (p *fakeDisplayPower) ActiveUntil(string) int64 { return p.until }
func attachPower(e *Engine) *fakeDisplayPower {
	p := &fakeDisplayPower{desktop: Desktop{SessionID: "logged-in", FrontPID: 42, Display: Display{ID: 1}}}
	e.cfg.Power = p
	return p
}
func prepareInput(id string) ActInput {
	return ActInput{WorkID: "work_test", OperationID: id, Tool: "prepare_desktop"}
}

func TestDisplayReadOnlyNeverWakes(t *testing.T) {
	e, _, _, _ := peekFixture(t)
	p := attachPower(e)
	for _, tool := range []string{"display_status", "see"} {
		if _, err := e.ObserveResult(context.Background(), ObserveInput{WorkID: "work_test", Tool: tool}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tool := range []string{"prepare_desktop", "release_desktop", "display_status"} {
		out, err := e.ObserveResult(context.Background(), ObserveInput{WorkID: "work_test", Tool: "help", Arguments: map[string]any{"tool": tool}})
		if err != nil || out["tool"] != tool {
			t.Fatal(out, err)
		}
	}
	if p.holds != 0 || p.releases != 0 {
		t.Fatal("read operation changed power")
	}
	_, err := e.ObserveResult(context.Background(), ObserveInput{WorkID: "work_test", Tool: "prepare_desktop"})
	code(t, err, "desktop_write_requires_act")
}
func TestDisplayPrepareReleaseReplayBothBackends(t *testing.T) {
	for _, backend := range []string{"native", "peekaboo"} {
		t.Run(backend, func(t *testing.T) {
			var e *Engine
			if backend == "native" {
				e, _ = fixture(t)
			} else {
				e, _, _, _ = peekFixture(t)
			}
			p := attachPower(e)
			in := prepareInput("prepare")
			out, err := e.ActResult(context.Background(), in)
			if err != nil || out["state"] != "desktop_ready" || out["successful"] != true || out["_image"] == nil {
				t.Fatal(out, err)
			}
			if p.holds != 1 || p.until == 0 || out["input_events_sent"] != 0 || out["unlocked_by_tool"] != false {
				t.Fatal("wrong power semantics", out)
			}
			before, err := os.ReadFile(e.operationPath("prepare"))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(before), "_image") || strings.Contains(string(before), "snapshot_id") {
				t.Fatal("screenshot journaled")
			}
			again, err := e.ActResult(context.Background(), in)
			if err != nil || p.holds != 1 || again["replayed"] != true || again["_image"] != nil || again["result_is_historical"] != true {
				t.Fatal(again, err)
			}
			_, err = e.ActResult(context.Background(), ActInput{WorkID: "work_test", OperationID: "prepare", Tool: "prepare_desktop", Arguments: map[string]any{"hold_seconds": 10}})
			code(t, err, "operation_conflict")
			release, err := e.ActResult(context.Background(), ActInput{WorkID: "work_test", OperationID: "release", Tool: "release_desktop"})
			if err != nil || release["state"] != "released" || p.until != 0 {
				t.Fatal(release, err)
			}
			replay, err := e.ActResult(context.Background(), in)
			if err != nil || p.holds != 1 || replay["current_hold_until_ms"] != int64(0) {
				t.Fatal("historical replay relit screen", replay, err)
			}
			state, _ := e.state()
			if state.Owner != "" {
				t.Fatal("lease not released")
			}
		})
	}
}
func TestDisplayLockedPausedAndOwnershipRefuseBeforeWake(t *testing.T) {
	for _, kind := range []string{"locked", "paused", "owned"} {
		t.Run(kind, func(t *testing.T) {
			e, _, _, _ := peekFixture(t)
			p := attachPower(e)
			want := ""
			switch kind {
			case "locked":
				p.desktop.Locked = true
				want = "desktop_locked"
			case "paused":
				if err := Pause(e.cfg.Directory); err != nil {
					t.Fatal(err)
				}
				want = "desktop_paused"
			case "owned":
				if err := e.saveState(desktopState{Generation: 1, Owner: e.owner("work_other"), UntilMS: e.nowMS() + 300000}); err != nil {
					t.Fatal(err)
				}
				want = "desktop_owned"
			}
			_, err := e.ActResult(context.Background(), prepareInput("refused"))
			code(t, err, want)
			if p.holds != 0 {
				t.Fatal("refused work woke display")
			}
			if _, err = os.Stat(e.operationPath("refused")); !os.IsNotExist(err) {
				t.Fatal("refused intent recorded")
			}
		})
	}
}
func TestDisplayInputBoundsAndUnknownIntent(t *testing.T) {
	e, _, _, _ := peekFixture(t)
	p := attachPower(e)
	for i, v := range []any{0, -1, 901, 1.2, "300", true} {
		in := prepareInput("invalid")
		in.Arguments = map[string]any{"hold_seconds": v}
		if _, err := e.ActResult(context.Background(), in); err == nil {
			t.Fatalf("accepted invalid duration %d", i)
		}
	}
	in := prepareInput("unknown")
	fp := hash([]any{"display-power-v1", in})
	if err := writeJSON(e.operationPath(in.OperationID), peekOperation{Fingerprint: fp, Status: "pending"}); err != nil {
		t.Fatal(err)
	}
	_, err := e.ActResult(context.Background(), in)
	code(t, err, "outcome_unknown")
	if p.holds != 0 {
		t.Fatal("bad requests woke display")
	}
}
func TestDisplayCaptureFailureReleasesAndKeepsFailure(t *testing.T) {
	e, peek, _, _ := peekFixture(t)
	p := attachPower(e)
	peek.run = func(context.Context, []string, *os.File, string) ([]byte, error) {
		return []byte(`{"success":false,"error":{"code":"CAPTURE_FAILED","message":"locked after wake"}}`), nil
	}
	in := prepareInput("fail-capture")
	out, err := e.ActResult(context.Background(), in)
	if err != nil || out["successful"] != false || out["_tool_error"] != true || out["hold_released"] != true || p.until != 0 || out["observation_error"] == nil {
		t.Fatal(out, err)
	}
	replay, err := e.ActResult(context.Background(), in)
	if err != nil || replay["_tool_error"] != true || p.holds != 1 {
		t.Fatal("failure replayed", replay, err)
	}
	p.releaseErr = errors.New("release not confirmed")
	out, err = e.ActResult(context.Background(), prepareInput("fail-release"))
	if err != nil || out["hold_released"] != false || out["release_error"] == nil {
		t.Fatal("release error hidden", out, err)
	}
}
func TestDisplayCancellationAndUnavailableSupport(t *testing.T) {
	e, _, _, _ := peekFixture(t)
	_, err := e.ActResult(context.Background(), prepareInput("not-configured"))
	code(t, err, "display_power_unavailable")
	p := attachPower(e)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = e.ActResult(ctx, prepareInput("cancelled"))
	if !errors.Is(err, context.Canceled) || p.holds != 0 {
		t.Fatal(err)
	}
}
func TestDisplayCaffeinateArgumentsAreBoundedAndHostOwned(t *testing.T) {
	want := []string{"-d", "-i", "-u", "-t", "300", "-w", "42"}
	if !reflect.DeepEqual(displayCaffeinateArgs(300, 42), want) {
		t.Fatal("wrong native wake/hold flags")
	}
}
func TestDisplayProcessHoldReleasePauseAndExpiry(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX process-lifecycle fixture")
	}
	m := &displayHolds{holds: map[string]*displayHold{}}
	pause := filepath.Join(t.TempDir(), "PAUSED")
	t.Cleanup(func() { _ = m.release("one"); _ = m.release("two") })
	if _, err := m.start(context.Background(), "one", 10, pause, "/bin/sleep", []string{"20"}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.start(context.Background(), "two", 10, pause, "/bin/sleep", []string{"20"}); err != nil {
		t.Fatal(err)
	}
	if err := m.release("one"); err != nil {
		t.Fatal(err)
	}
	if m.activeUntil("one") != 0 || m.activeUntil("two") == 0 {
		t.Fatal("release affected another owner")
	}
	if err := os.WriteFile(pause, []byte("paused"), 0600); err != nil {
		t.Fatal(err)
	}
	until := time.Now().Add(3 * time.Second)
	for m.activeUntil("two") != 0 && time.Now().Before(until) {
		time.Sleep(20 * time.Millisecond)
	}
	if m.activeUntil("two") != 0 {
		t.Fatal("local pause did not release assertion process")
	}
	os.Remove(pause)
	if _, err := m.start(context.Background(), "one", 1, pause, "/bin/sleep", []string{"20"}); err != nil {
		t.Fatal(err)
	}
	until = time.Now().Add(3 * time.Second)
	for m.activeUntil("one") != 0 && time.Now().Before(until) {
		time.Sleep(20 * time.Millisecond)
	}
	if m.activeUntil("one") != 0 {
		t.Fatal("orphan assertion did not expire")
	}
}
