package computer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func peekFixture(t *testing.T) (*Engine, *Peekaboo, *int, *[][]string) {
	t.Helper()
	root := t.TempDir()
	count := 0
	commands := [][]string{}
	p := &Peekaboo{CLI: "/fixture/peekaboo", Socket: "/fixture/bridge.sock", Directory: filepath.Join(root, "captures")}
	p.run = func(_ context.Context, args []string, _ *os.File, _ string) ([]byte, error) {
		commands = append(commands, append([]string{}, args...))
		if args[0] == "see" {
			for i, a := range args {
				if a == "--path" {
					var b bytes.Buffer
					_ = png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 160, 90)))
					if err := os.WriteFile(args[i+1], b.Bytes(), 0600); err != nil {
						return nil, err
					}
				}
			}
			return []byte(`{"success":true,"debug_logs":["not published"],"data":{"snapshot_id":"ps1_0123456789abcdef0123456789abcdef","ui_elements":[{"id":"B1","role":"button","label":"Click test"}]}}`), nil
		}
		count++
		return []byte(`{"success":true,"data":{"message":"may contain private typed text"}}`), nil
	}
	e, err := New(Config{Directory: filepath.Join(root, "desktop"), Namespace: "test:instance", Peekaboo: p, ValidateWork: func(context.Context, string) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	return e, p, &count, &commands
}
func peekObserve(t *testing.T, e *Engine) map[string]any {
	t.Helper()
	out, err := e.ObserveResult(context.Background(), ObserveInput{WorkID: "work_test", Tool: "see", Arguments: map[string]any{"app": "dev.test", "window_id": 42}})
	if err != nil {
		t.Fatal(err)
	}
	return out
}
func peekAction(o map[string]any, id string) ActInput {
	return ActInput{WorkID: "work_test", OperationID: id, ObservationID: o["observation_id"].(string), Tool: "click", Arguments: map[string]any{"on": "B1"}}
}
func TestPeekabooReadOnlyRoutingAndBoundedPreview(t *testing.T) {
	e, _, _, cmds := peekFixture(t)
	o := peekObserve(t, e)
	if o["backend"] != "peekaboo" || o["successful"] != true || len(o["_image"].([]byte)) == 0 {
		t.Fatal(o)
	}
	raw := o["backend_result"].(map[string]any)
	if raw["debug_logs"] != nil {
		t.Fatal("debug logs leaked")
	}
	args := (*cmds)[0]
	if !strings.Contains(strings.Join(args, " "), "--bridge-socket /fixture/bridge.sock") || strings.Contains(strings.Join(args, " "), "--no-remote") {
		t.Fatal(args)
	}
	_, err := e.ObserveResult(context.Background(), ObserveInput{WorkID: "work_test", Tool: "click"})
	code(t, err, "desktop_write_requires_act")
	_, err = e.ObserveResult(context.Background(), ObserveInput{WorkID: "work_test", Tool: "see", Arguments: map[string]any{"analyze": "do it"}})
	code(t, err, "invalid_desktop_argument")
}
func TestPeekabooSnapshotBindingReplayAndNoPrivateJournal(t *testing.T) {
	e, _, count, cmds := peekFixture(t)
	o := peekObserve(t, e)
	in := peekAction(o, "op_semantic")
	result, err := e.ActResult(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if result["state"] != "backend_completed" || result["application_effect_verified"] != false || result["observation"] == nil {
		t.Fatal(result)
	}
	sent := strings.Join((*cmds)[1], " ")
	for _, part := range []string{"--on B1", "--app dev.test", "--window-id 42", "--snapshot ps1_0123456789abcdef0123456789abcdef"} {
		if !strings.Contains(sent, part) {
			t.Fatalf("missing %s in %s", part, sent)
		}
	}
	before := *count
	replay, err := e.ActResult(context.Background(), in)
	if err != nil || replay["replayed"] != true || *count != before {
		t.Fatal("input repeated", replay, err)
	}
	body, err := os.ReadFile(e.operationPath(in.OperationID))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(body, []byte("private typed text")) || bytes.Contains(body, []byte("ui_elements")) || bytes.Contains(body, []byte("_image")) {
		t.Fatal("journal contains backend private payload")
	}
	in.Arguments = map[string]any{"on": "B2"}
	_, err = e.ActResult(context.Background(), in)
	code(t, err, "operation_conflict")
}
func TestPeekabooTargetSnapshotAndPauseRefuseBeforeDispatch(t *testing.T) {
	e, _, count, _ := peekFixture(t)
	o := peekObserve(t, e)
	in := peekAction(o, "op_wrong_target")
	in.Arguments["app"] = "dev.other"
	_, err := e.ActResult(context.Background(), in)
	code(t, err, "target_changed")
	in = peekAction(o, "op_wrong_snapshot")
	in.Arguments["snapshot"] = "not-the-observed-snapshot"
	_, err = e.ActResult(context.Background(), in)
	code(t, err, "snapshot_mismatch")
	if err = Pause(e.cfg.Directory); err != nil {
		t.Fatal(err)
	}
	in = peekAction(o, "op_paused")
	_, err = e.ActResult(context.Background(), in)
	code(t, err, "desktop_paused")
	if *count != 0 {
		t.Fatal("refused input was dispatched")
	}
}
func TestPeekabooExpiredAndBackendChangedObservation(t *testing.T) {
	e, _, count, _ := peekFixture(t)
	o := peekObserve(t, e)
	clock := e.cfg.Clock
	e.cfg.Clock = func() time.Time { return clock().Add(time.Minute) }
	_, err := e.ActResult(context.Background(), peekAction(o, "expired"))
	code(t, err, "observation_stale")
	if *count != 0 {
		t.Fatal("stale input executed")
	}
}
func TestPeekabooUncertainResponseNeverReplayed(t *testing.T) {
	e, p, count, _ := peekFixture(t)
	old := p.run
	o := peekObserve(t, e)
	p.run = func(ctx context.Context, args []string, g *os.File, pause string) ([]byte, error) {
		if args[0] == "click" {
			*count++
			return nil, errors.New("lost confirmation")
		}
		return old(ctx, args, g, pause)
	}
	in := peekAction(o, "op_uncertain")
	r, err := e.ActResult(context.Background(), in)
	if err != nil || r["state"] != "unknown" {
		t.Fatal(r, err)
	}
	n := *count
	r, err = e.ActResult(context.Background(), in)
	if err != nil || r["state"] != "unknown" || r["replayed"] != true || *count != n {
		t.Fatal("uncertain input replayed", r, err)
	}
}
func TestPeekabooUpstreamFailureRetainedAndNoNativeFallback(t *testing.T) {
	e, p, _, _ := peekFixture(t)
	p.run = func(context.Context, []string, *os.File, string) ([]byte, error) {
		return []byte(`{"success":false,"error":{"code":"CAPTURE_FAILED","message":"session locked"}}`), nil
	}
	r, err := e.ObserveResult(context.Background(), ObserveInput{WorkID: "work_test"})
	if err != nil || r["state"] != "observation_failed" || r["_tool_error"] != true {
		t.Fatal(r, err)
	}
	if r["observation_id"] != nil || r["_image"] != nil {
		t.Fatal("failure invented an observation")
	}
}
func TestPeekabooHelpAndArgumentContract(t *testing.T) {
	e, _, _, commands := peekFixture(t)
	r, err := e.ObserveResult(context.Background(), ObserveInput{WorkID: "work_test", Tool: "help", Arguments: map[string]any{"tool": "menu_click"}})
	if err != nil || r["tool"] != "menu_click" || len(*commands) != 0 {
		t.Fatal(r, err)
	}
	for _, arg := range []map[string]any{{"no_remote": true}, {"bridge_socket": "/other"}, {"text": "wrong"}, {"window_id": 1.5}, {"app": "x", "pid": 4}} {
		if _, err = peekArgs("see", arg); err == nil {
			t.Fatal("accepted invalid arguments", arg)
		}
	}
	got, err := peekArgs("type", map[string]any{"text": "中文 🧪; $(touch nope)", "clear": true})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, []string{"type", "--clear", "--text", "中文 🧪; $(touch nope)"}) {
		t.Fatal(got)
	}
	if _, err = peekArgs("drag", map[string]any{"from": "1,2", "to": "3,4"}); err == nil {
		t.Fatal("global input had no explicit foreground flag")
	}
}
func TestPeekabooReleaseAndNativeInputShape(t *testing.T) {
	e, _, _, _ := peekFixture(t)
	o := peekObserve(t, e)
	in := peekAction(o, "op_shape")
	in.Actions = []Action{{Type: "key", Key: "a"}}
	_, err := e.ActResult(context.Background(), in)
	code(t, err, "peekaboo_arguments_required")
	r, err := e.ActResult(context.Background(), ActInput{WorkID: "work_test", OperationID: "release", Mode: "release"})
	if err != nil || r["state"] != "released" {
		t.Fatal(r, err)
	}
}
func TestPeekabooFrameScalingKeepsOriginalDimensions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "large.png")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	_ = png.Encode(f, image.NewRGBA(image.Rect(0, 0, 1920, 1080)))
	f.Close()
	b, w, h, ow, oh, err := boundedPeekImage(path)
	if err != nil {
		t.Fatal(err)
	}
	if w != 1280 || h != 720 || ow != 1920 || oh != 1080 || len(b) > MaxImageBytes {
		t.Fatal(w, h, ow, oh, len(b))
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(b))
	if err != nil || cfg.Width != w || cfg.Height != h {
		t.Fatal(cfg, err)
	}
}
func TestPeekabooProtocolRejectsMissingFlagAndMultipleObjects(t *testing.T) {
	_, p, _, _ := peekFixture(t)
	for _, body := range []string{`{}`, `{"success":true} {"success":false}`, `not json`} {
		p.run = func(context.Context, []string, *os.File, string) ([]byte, error) { return []byte(body), nil }
		_, err := p.Call(context.Background(), "status", nil, nil, "")
		if err == nil {
			t.Fatal("invalid protocol accepted", body)
		}
	}
}
func TestPeekabooSuccessfulReadWithoutImageFails(t *testing.T) {
	_, p, _, _ := peekFixture(t)
	p.run = func(context.Context, []string, *os.File, string) ([]byte, error) {
		return json.Marshal(map[string]any{"success": true})
	}
	_, err := p.Call(context.Background(), "see", nil, nil, "")
	code(t, err, "peekaboo_missing_image")
}
