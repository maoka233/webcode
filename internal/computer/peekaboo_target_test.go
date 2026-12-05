package computer

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestPeekabooFocusPinsResolvedWindowWithoutLegacySnapshot(t *testing.T) {
	e, p, _, commands := peekFixture(t)
	old := p.run
	p.run = func(ctx context.Context, args []string, g *os.File, pause string) ([]byte, error) {
		b, err := old(ctx, args, g, pause)
		if err != nil || args[0] != "see" {
			return b, err
		}
		var v map[string]any
		if err = json.Unmarshal(b, &v); err != nil {
			return nil, err
		}
		v["data"].(map[string]any)["coordinate_context"] = map[string]any{"window": map[string]any{"window_id": 42}}
		return json.Marshal(v)
	}
	o, err := e.ObserveResult(context.Background(), ObserveInput{WorkID: "work_test", Tool: "see", Arguments: map[string]any{"app": "dev.test"}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.ActResult(context.Background(), ActInput{WorkID: "work_test", OperationID: "focus", ObservationID: o["observation_id"].(string), Tool: "focus_window", Arguments: map[string]any{"verify": true}})
	if err != nil {
		t.Fatal(err)
	}
	cmd := strings.Join((*commands)[1], " ")
	if !strings.Contains(cmd, "window focus --app dev.test --verify --window-id 42") || strings.Contains(cmd, "--snapshot") {
		t.Fatalf("focus not bound to resolved window: %s", cmd)
	}
}

func TestPeekabooRejectsCaptureFromUnexpectedWindow(t *testing.T) {
	e, p, _, _ := peekFixture(t)
	old := p.run
	p.run = func(ctx context.Context, args []string, g *os.File, pause string) ([]byte, error) {
		b, err := old(ctx, args, g, pause)
		if err != nil || args[0] != "see" {
			return b, err
		}
		var v map[string]any
		if err = json.Unmarshal(b, &v); err != nil {
			return nil, err
		}
		v["data"].(map[string]any)["coordinate_context"] = map[string]any{"window": map[string]any{"window_id": 99}}
		return json.Marshal(v)
	}
	_, err := e.ObserveResult(context.Background(), ObserveInput{WorkID: "work_test", Arguments: map[string]any{"window_id": 42}})
	code(t, err, "target_changed")
	if _, err = os.Stat(e.observationPath("work_test")); !os.IsNotExist(err) {
		t.Fatal("mismatching window published observation")
	}
}
