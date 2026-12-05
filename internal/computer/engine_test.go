package computer

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type testDriver struct {
	mu                       sync.Mutex
	frame                    Frame
	calls                    int
	captureCalls             int
	inspectError, errorAfter error
	executeError             error
	dispatchFault            *Fault
	countOverride            *int
	actions                  []Action
	entered                  chan struct{}
	release                  chan struct{}
}

func (d *testDriver) Inspect(ctx context.Context, _ uint32) (Desktop, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.frame.Desktop, d.inspectError
}
func (d *testDriver) Capture(ctx context.Context, _ uint32) (Frame, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.captureCalls++
	if d.calls > 0 && d.errorAfter != nil {
		return Frame{}, d.errorAfter
	}
	f := d.frame
	f.Image = bytes.Clone(f.Image)
	return f, nil
}
func (d *testDriver) Execute(ctx context.Context, _ Desktop, a []Action, _ *os.File, _ string) (DispatchResult, error) {
	d.mu.Lock()
	d.calls++
	d.actions = a
	entered, release := d.entered, d.release
	d.mu.Unlock()
	if entered != nil {
		close(entered)
	}
	if release != nil {
		select {
		case <-release:
		case <-ctx.Done():
			return DispatchResult{}, ctx.Err()
		}
	}
	n := len(a)
	if d.countOverride != nil {
		n = *d.countOverride
	}
	return DispatchResult{Completed: n, Error: d.dispatchFault}, d.executeError
}
func fixture(t *testing.T) (*Engine, *testDriver) {
	t.Helper()
	var b bytes.Buffer
	_ = png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 100, 80)))
	d := &testDriver{frame: Frame{Width: 100, Height: 80, MIME: "image/png", Image: b.Bytes(), Desktop: Desktop{SessionID: "501:1:boot", FrontPID: 99, FrontApp: "dev.test", ScreenAllowed: true, InputAllowed: true, Display: Display{ID: 1, X: -1440, Y: 100, Width: 1440, Height: 900, PixelWidth: 2880, PixelHeight: 1800}}}}
	e, err := New(Config{Directory: filepath.Join(t.TempDir(), "desktop"), Namespace: "mac:inst_example", Driver: d, ValidateWork: func(_ context.Context, w string) error {
		if strings.HasPrefix(w, "work_") {
			return nil
		}
		return fault("work_not_found", "missing")
	}})
	if err != nil {
		t.Fatal(err)
	}
	return e, d
}
func f64(x float64) *float64 { return &x }
func observe(t *testing.T, e *Engine, work string) *Observation {
	t.Helper()
	o, err := e.Observe(context.Background(), ObserveInput{WorkID: work})
	if err != nil {
		t.Fatal(err)
	}
	return o
}
func input(o *Observation, op string) ActInput {
	return ActInput{WorkID: o.WorkID, OperationID: op, ObservationID: o.ID, Actions: []Action{{Type: "click", X: f64(50), Y: f64(40)}}}
}
func code(t *testing.T, err error, want string) {
	t.Helper()
	var f *Fault
	if !errors.As(err, &f) || f.Code != want {
		t.Fatalf("expected %s; got %v", want, err)
	}
}

func TestObserveReturnsImageButPersistsMetadataOnly(t *testing.T) {
	e, _ := fixture(t)
	o := observe(t, e, "work_a")
	if len(o.Frame.Image) == 0 {
		t.Fatal("no image")
	}
	b, err := os.ReadFile(e.observationPath("work_a"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(b, []byte(`"image"`)) {
		t.Fatal("image persisted")
	}
	m := ObserveMap(o)
	if _, ok := m["_image"].([]byte); !ok {
		t.Fatal("not MCP image bytes")
	}
}
func TestActMapsRetinaAndNegativeDisplayOrigin(t *testing.T) {
	e, d := fixture(t)
	in := input(observe(t, e, "work_a"), "op1")
	r, err := e.Act(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if r.State != "input_dispatched" || r.ApplicationEffectVerified || r.Observation == nil {
		t.Fatalf("bad result %+v", r)
	}
	if *d.actions[0].X != -720 || *d.actions[0].Y != 550 {
		t.Fatalf("wrong coordinates %+v", d.actions[0])
	}
	if *in.Actions[0].X != 50 {
		t.Fatal("mutated caller input")
	}
}
func TestOperationReplayNeverClicksTwiceOrReplaysImage(t *testing.T) {
	e, d := fixture(t)
	in := input(observe(t, e, "work_a"), "op1")
	if _, err := e.Act(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	r, err := e.Act(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if !r.Replayed || !r.ScreenshotNotReplayed || len(r.Observation.Frame.Image) != 0 || d.calls != 1 {
		t.Fatalf("bad replay %+v calls=%d", r, d.calls)
	}
}
func TestOperationReplayAfterEngineReopen(t *testing.T) {
	e, d := fixture(t)
	in := input(observe(t, e, "work_a"), "op1")
	_, _ = e.Act(context.Background(), in)
	e2, err := New(e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	r, err := e2.Act(context.Background(), in)
	if err != nil || !r.Replayed || d.calls != 1 {
		t.Fatalf("%+v %v", r, err)
	}
}
func TestOperationConflict(t *testing.T) {
	e, _ := fixture(t)
	in := input(observe(t, e, "work_a"), "same")
	_, _ = e.Act(context.Background(), in)
	in.Actions[0].X = f64(2)
	_, err := e.Act(context.Background(), in)
	code(t, err, "operation_conflict")
}
func TestOperationWorkScopeIsInFingerprint(t *testing.T) {
	e, _ := fixture(t)
	in := input(observe(t, e, "work_a"), "same")
	_, _ = e.Act(context.Background(), in)
	in.WorkID = "work_b"
	_, err := e.Act(context.Background(), in)
	code(t, err, "operation_conflict")
}
func TestPendingIntentIsNotReplayed(t *testing.T) {
	e, d := fixture(t)
	in := input(observe(t, e, "work_a"), "pending")
	normalized := in
	normalized.Mode = "actions"
	if err := writeJSON(e.operationPath(in.OperationID), operationRecord{Fingerprint: hash(normalized), Status: "pending"}); err != nil {
		t.Fatal(err)
	}
	r, err := e.Act(context.Background(), in)
	code(t, err, "outcome_unknown")
	if d.calls != 0 || r.State != "unknown" {
		t.Fatal("pending replayed")
	}
}
func TestDesktopLeaseBlocksOtherWorkAndReleaseTransfers(t *testing.T) {
	e, d := fixture(t)
	_, _ = e.Act(context.Background(), input(observe(t, e, "work_a"), "a1"))
	b := input(observe(t, e, "work_b"), "b1")
	_, err := e.Act(context.Background(), b)
	code(t, err, "desktop_owned")
	_, err = e.Act(context.Background(), ActInput{WorkID: "work_a", OperationID: "release", Mode: "release"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.Act(context.Background(), b)
	code(t, err, "observation_stale")
	_, err = e.Act(context.Background(), input(observe(t, e, "work_b"), "b2"))
	if err != nil || d.calls != 2 {
		t.Fatalf("%v %d", err, d.calls)
	}
}
func TestSharedDirectoryLocksAcrossNodeInstances(t *testing.T) {
	e, _ := fixture(t)
	o := observe(t, e, "work_a")
	gate, err := takeGate(e.cfg.Directory)
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Close()
	c := e.cfg
	c.Namespace = "mac:another_instance"
	e2, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	_, err = e2.Act(context.Background(), input(o, "op1"))
	code(t, err, "desktop_busy")
}
func TestConcurrentBatchesNotQueued(t *testing.T) {
	e, d := fixture(t)
	in := input(observe(t, e, "work_a"), "first")
	d.entered = make(chan struct{})
	d.release = make(chan struct{})
	done := make(chan error, 1)
	go func() { _, err := e.Act(context.Background(), in); done <- err }()
	<-d.entered
	in.OperationID = "second"
	_, err := e.Act(context.Background(), in)
	code(t, err, "desktop_busy")
	close(d.release)
	if err = <-done; err != nil {
		t.Fatal(err)
	}
}
func TestExpiredLeaseRequiresFreshObservation(t *testing.T) {
	e, _ := fixture(t)
	clock := time.Now()
	e.cfg.Clock = func() time.Time { return clock }
	_, _ = e.Act(context.Background(), input(observe(t, e, "work_a"), "a"))
	clock = clock.Add(LeaseTTL + time.Second)
	_, err := e.Act(context.Background(), input(observe(t, e, "work_b"), "b"))
	if err != nil {
		t.Fatal(err)
	}
}
func TestObserveSupersedesOldFrame(t *testing.T) {
	e, d := fixture(t)
	old := observe(t, e, "work_a")
	_ = observe(t, e, "work_a")
	_, err := e.Act(context.Background(), input(old, "a"))
	code(t, err, "observation_stale")
	if d.calls != 0 {
		t.Fatal("acted")
	}
}
func TestObservationCannotCrossWork(t *testing.T) {
	e, d := fixture(t)
	in := input(observe(t, e, "work_a"), "bad")
	in.WorkID = "work_b"
	_, err := e.Act(context.Background(), in)
	code(t, err, "observation_required")
	if d.calls != 0 {
		t.Fatal("acted")
	}
}
func TestObservationExpirationAndClockRollback(t *testing.T) {
	for _, delta := range []time.Duration{ObservationTTL + time.Second, -time.Second} {
		t.Run(delta.String(), func(t *testing.T) {
			e, _ := fixture(t)
			clock := time.Now()
			e.cfg.Clock = func() time.Time { return clock }
			o := observe(t, e, "work_a")
			clock = clock.Add(delta)
			_, err := e.Act(context.Background(), input(o, "a"))
			code(t, err, "observation_stale")
		})
	}
}
func TestDesktopChangeRejectsBeforeAnyInput(t *testing.T) {
	for _, which := range []string{"focus", "session", "geometry", "locked", "permission", "screen"} {
		t.Run(which, func(t *testing.T) {
			e, d := fixture(t)
			o := observe(t, e, "work_a")
			switch which {
			case "focus":
				d.frame.Desktop.FrontPID++
			case "session":
				d.frame.Desktop.SessionID = "other"
			case "geometry":
				d.frame.Desktop.Display.Width++
			case "locked":
				d.frame.Desktop.Locked = true
			case "permission":
				d.frame.Desktop.InputAllowed = false
			case "screen":
				d.frame.Desktop.ScreenAllowed = false
			}
			_, err := e.Act(context.Background(), input(o, "a"))
			if err == nil || d.calls != 0 {
				t.Fatalf("%s: %v calls=%d", which, err, d.calls)
			}
		})
	}
}
func TestAllActionsValidatedBeforeFirstEvent(t *testing.T) {
	e, d := fixture(t)
	in := input(observe(t, e, "work_a"), "bad")
	in.Actions = append(in.Actions, Action{Type: "shell", Text: "do not execute"})
	_, err := e.Act(context.Background(), in)
	code(t, err, "invalid_action")
	if d.calls != 0 {
		t.Fatal("executed valid prefix")
	}
}
func TestOutOfBoundsIsRejectedBeforeDispatch(t *testing.T) {
	e, d := fixture(t)
	in := input(observe(t, e, "work_a"), "bad")
	in.Actions[0].X = f64(100)
	_, err := e.Act(context.Background(), in)
	code(t, err, "coordinate_out_of_bounds")
	if d.calls != 0 {
		t.Fatal("acted")
	}
}
func TestNaNDoesNotPanicFingerprint(t *testing.T) {
	e, _ := fixture(t)
	in := input(observe(t, e, "work_a"), "bad")
	in.Actions[0].X = f64(math.NaN())
	_, err := e.Act(context.Background(), in)
	code(t, err, "invalid_action")
}
func TestPauseAndResumeInvalidatesFrames(t *testing.T) {
	e, d := fixture(t)
	o := observe(t, e, "work_a")
	if err := Pause(e.cfg.Directory); err != nil {
		t.Fatal(err)
	}
	_, err := e.Act(context.Background(), input(o, "paused"))
	code(t, err, "desktop_paused")
	seen := observe(t, e, "work_a")
	if !seen.Paused {
		t.Fatal("pause not reported")
	}
	if err = Resume(e.cfg.Directory); err != nil {
		t.Fatal(err)
	}
	_, err = e.Act(context.Background(), input(seen, "stale"))
	code(t, err, "observation_stale")
	_, err = e.Act(context.Background(), input(observe(t, e, "work_a"), "new"))
	if err != nil || d.calls != 1 {
		t.Fatal(err)
	}
}
func TestCancelledContextDoesNotDispatch(t *testing.T) {
	e, d := fixture(t)
	in := input(observe(t, e, "work_a"), "cancelled")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := e.Act(ctx, in)
	if !errors.Is(err, context.Canceled) || d.calls != 0 {
		t.Fatal(err)
	}
}
func TestCaptureFailureDoesNotEraseKnownInputOutcome(t *testing.T) {
	e, d := fixture(t)
	in := input(observe(t, e, "work_a"), "a")
	d.errorAfter = errors.New("capture broke")
	r, err := e.Act(context.Background(), in)
	code(t, err, "post_capture_failed")
	if r.State != "input_dispatched" || r.ActionsDispatched != 1 {
		t.Fatal(r)
	}
	r, err = e.Act(context.Background(), in)
	code(t, err, "post_capture_failed")
	if !r.Replayed || d.calls != 1 {
		t.Fatal("replayed input")
	}
}
func TestPartialAndUnknownStayNonSuccess(t *testing.T) {
	for _, which := range []string{"partial", "unknown", "badcount"} {
		t.Run(which, func(t *testing.T) {
			e, d := fixture(t)
			in := input(observe(t, e, "work_a"), "a")
			in.Actions = append(in.Actions, Action{Type: "wait", WaitMS: 1})
			one := 1
			d.countOverride = &one
			switch which {
			case "partial":
				d.dispatchFault = &Fault{Code: "desktop_changed", Message: "focus changed"}
			case "unknown":
				d.executeError = errors.New("transport died")
			case "badcount":
				bad := 900
				d.countOverride = &bad
			}
			r, err := e.Act(context.Background(), in)
			if err == nil || r.State == "input_dispatched" || r.ApplicationEffectVerified {
				t.Fatalf("%+v %v", r, err)
			}
			_, _ = e.Act(context.Background(), in)
			if d.calls != 1 {
				t.Fatal("replayed partial/unknown")
			}
		})
	}
}
func TestJournalContainsNoTextOrImage(t *testing.T) {
	e, _ := fixture(t)
	in := input(observe(t, e, "work_a"), "private")
	in.Actions = []Action{{Type: "type", Text: "私密文本-secret-987"}}
	_, err := e.Act(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(e.operationPath("private"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(b, []byte("secret-987")) || bytes.Contains(b, []byte(`"image":`)) {
		t.Fatal("private data journaled")
	}
}
func TestJournalCapacityDoesNotEvictDedupRecords(t *testing.T) {
	e, d := fixture(t)
	in := input(observe(t, e, "work_a"), "full")
	dir := filepath.Join(e.cfg.Directory, "operations")
	for i := 0; i < MaxOperations; i++ {
		f, err := os.CreateTemp(dir, "op-")
		if err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
	_, err := e.Act(context.Background(), in)
	code(t, err, "operation_capacity")
	if d.calls != 0 {
		t.Fatal("acted")
	}
}
func TestCorruptStateFailsClosed(t *testing.T) {
	e, d := fixture(t)
	o := observe(t, e, "work_a")
	if err := os.WriteFile(filepath.Join(e.cfg.Directory, "desktop.json"), []byte("bad json"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := e.Act(context.Background(), input(o, "a"))
	code(t, err, "state_corrupt")
	if d.calls != 0 {
		t.Fatal("acted")
	}
}
func TestResultMapContainsActualImageBytes(t *testing.T) {
	e, _ := fixture(t)
	r, err := e.Act(context.Background(), input(observe(t, e, "work_a"), "a"))
	if err != nil {
		t.Fatal(err)
	}
	m := ResultMap(r)
	if _, ok := m["_image"].([]byte); !ok || m["mime_type"] != "image/png" {
		t.Fatal(m)
	}
}
func TestUnknownWorkAndPathLikeIDsRejected(t *testing.T) {
	e, _ := fixture(t)
	for _, w := range []string{"../../private", "unknown"} {
		_, err := e.Observe(context.Background(), ObserveInput{WorkID: w})
		if err == nil {
			t.Fatal("accepted invalid work")
		}
	}
}
