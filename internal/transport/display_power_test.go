package transport

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"webcode/internal/computer"
	"webcode/internal/node"
)

type displayTestDriver struct {
	frame computer.Frame
	holds int
	until int64
}

func (d *displayTestDriver) Inspect(context.Context, uint32) (computer.Desktop, error) {
	return d.frame.Desktop, nil
}
func (d *displayTestDriver) Capture(context.Context, uint32) (computer.Frame, error) {
	return d.frame, nil
}
func (d *displayTestDriver) Execute(context.Context, computer.Desktop, []computer.Action, *os.File, string) (computer.DispatchResult, error) {
	panic("power tools must not send application input")
}

type displayTestPower struct{ d *displayTestDriver }

func (p displayTestPower) Inspect(ctx context.Context) (computer.Desktop, error) {
	return p.d.Inspect(ctx, 0)
}
func (p displayTestPower) Hold(_ context.Context, _ string, s int) (int64, error) {
	p.d.holds++
	p.d.until = time.Now().Add(time.Duration(s) * time.Second).UnixMilli()
	return p.d.until, nil
}
func (p displayTestPower) Release(string) error     { p.d.until = 0; return nil }
func (p displayTestPower) ActiveUntil(string) int64 { return p.d.until }

type displayTestBackend struct {
	Backend
	e *computer.Engine
}

func (b displayTestBackend) ComputerObserve(ctx context.Context, in node.ComputerObserveInput) (node.Result, error) {
	return b.e.ObserveResult(ctx, in)
}
func (b displayTestBackend) ComputerAct(ctx context.Context, in node.ComputerActInput) (node.Result, error) {
	return b.e.ActResult(ctx, in)
}

func TestDisplayPowerThroughExistingMCPInputs(t *testing.T) {
	f := setup(t)
	w := newWork(t, f, "display-open")
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 40, 30))); err != nil {
		t.Fatal(err)
	}
	driver := &displayTestDriver{frame: computer.Frame{Width: 40, Height: 30, MIME: "image/png", Image: buf.Bytes(), Desktop: computer.Desktop{SessionID: "fixture", FrontPID: 42, ScreenAllowed: true, InputAllowed: true, Display: computer.Display{ID: 1, Width: 40, Height: 30, PixelWidth: 40, PixelHeight: 30}}}}
	e, err := computer.New(computer.Config{Directory: filepath.Join(t.TempDir(), "desktop"), Namespace: "test:instance", Driver: driver, Power: displayTestPower{driver}, ValidateWork: func(ctx context.Context, id string) error { _, err := f.n.Work(ctx, id); return err }})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(HTTPHandler(displayTestBackend{Backend: f.n, e: e}, HTTPOptions{}))
	defer server.Close()
	client := connect(t, server.URL+"/mcp")
	status := call(t, client, "computer_observe", map[string]any{"work_id": w, "tool": "display_status"})
	if status["hold_active"] != false || driver.holds != 0 {
		t.Fatal("read woke screen")
	}
	args := map[string]any{"work_id": w, "operation_id": "prepare-http", "tool": "prepare_desktop", "arguments": map[string]any{"hold_seconds": 60}}
	out := call(t, client, "computer_act", args)
	if out["state"] != "desktop_ready" || driver.holds != 1 {
		t.Fatal(out)
	}
	again := call(t, client, "computer_act", args)
	if again["replayed"] != true || driver.holds != 1 {
		t.Fatal("transport retry repeated wake")
	}
	released := call(t, client, "computer_act", map[string]any{"work_id": w, "operation_id": "release-http", "tool": "release_desktop"})
	if released["state"] != "released" || driver.until != 0 {
		t.Fatal(released)
	}
}
