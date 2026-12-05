package gateway_test

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"webcode/internal/computer"
	"webcode/internal/gateway"
	"webcode/internal/node"
	"webcode/internal/transport"
)

// Exercises actual MCP servers/clients, routing and the durable computer engine.
// The only substituted component is native I/O: images are synthetic, no GUI input.
type desktopProtocolDriver struct {
	frame   computer.Frame
	calls   atomic.Int32
	partial atomic.Bool
}

func (d *desktopProtocolDriver) Inspect(context.Context, uint32) (computer.Desktop, error) {
	return d.frame.Desktop, nil
}
func (d *desktopProtocolDriver) Capture(context.Context, uint32) (computer.Frame, error) {
	return d.frame, nil
}
func (d *desktopProtocolDriver) Execute(_ context.Context, _ computer.Desktop, a []computer.Action, _ *os.File, _ string) (computer.DispatchResult, error) {
	d.calls.Add(1)
	if d.partial.Load() {
		return computer.DispatchResult{Completed: 1, Error: &computer.Fault{Code: "desktop_changed", Message: "Synthetic focus change."}}, nil
	}
	return computer.DispatchResult{Completed: len(a)}, nil
}

type desktopProtocolNode struct {
	*node.Node
	e *computer.Engine
}

func (n *desktopProtocolNode) ComputerObserve(ctx context.Context, in node.ComputerObserveInput) (node.Result, error) {
	o, err := n.e.Observe(ctx, in)
	if err != nil {
		return nil, err
	}
	return computer.ObserveMap(o), nil
}
func (n *desktopProtocolNode) ComputerAct(ctx context.Context, in node.ComputerActInput) (node.Result, error) {
	r, err := n.e.Act(ctx, in)
	if err != nil && r.State == "" {
		return nil, err
	}
	out := computer.ResultMap(r)
	out["work_id"] = in.WorkID
	if err != nil {
		out["error"] = computer.AsFault(err)
	}
	return out, nil
}
func hasDesktopImage(r *mcp.CallToolResult, want []byte) bool {
	for _, c := range r.Content {
		if im, ok := c.(*mcp.ImageContent); ok && im.MIMEType == "image/png" && bytes.Equal(im.Data, want) {
			return true
		}
	}
	return false
}
func TestComputerMCPGatewayImageReplayAndPartialOutcome(t *testing.T) {
	root := t.TempDir()
	n, err := node.Open(node.Config{StateDir: filepath.Join(root, "state"), NodeID: "desktop", Root: root, Executable: testBinary})
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	var pngData bytes.Buffer
	if err = png.Encode(&pngData, image.NewRGBA(image.Rect(0, 0, 32, 24))); err != nil {
		t.Fatal(err)
	}
	d := &desktopProtocolDriver{frame: computer.Frame{Width: 32, Height: 24, MIME: "image/png", Image: pngData.Bytes(), Desktop: computer.Desktop{SessionID: "synthetic-login", FrontPID: 42, FrontApp: "dev.synthetic", ScreenAllowed: true, InputAllowed: true, Display: computer.Display{ID: 1, Width: 1600, Height: 900, PixelWidth: 3200, PixelHeight: 1800}}}}
	e, err := computer.New(computer.Config{Directory: filepath.Join(root, "desktop-state"), Namespace: n.NodeID + ":" + n.InstanceID, Driver: d, ValidateWork: func(ctx context.Context, id string) error { _, err := n.Work(ctx, id); return err }})
	if err != nil {
		t.Fatal(err)
	}
	peer := &desktopProtocolNode{Node: n, e: e}
	origin := httptest.NewServer(transport.HTTPHandler(peer, transport.HTTPOptions{NodeID: n.NodeID, InstanceID: n.InstanceID}))
	defer origin.Close()
	g, err := gateway.New(gateway.Config{Nodes: []gateway.NodeConfig{{NodeID: n.NodeID, InstanceID: n.InstanceID, Endpoint: origin.URL + "/mcp", AllowLoopbackHTTP: true}}})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	server := httptest.NewServer(transport.HTTPHandler(g, transport.HTTPOptions{Gateway: true}))
	defer server.Close()
	s := connect(t, server.URL+"/mcp", nil)
	tools, err := s.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) != 13 {
		t.Fatalf("expected stable 13 tools, got %d", len(tools.Tools))
	}
	seen := map[string]bool{}
	for _, tool := range tools.Tools {
		if seen[tool.Name] {
			t.Fatal("duplicate tool", tool.Name)
		}
		seen[tool.Name] = true
		if tool.Name == "computer_observe" && (tool.Annotations == nil || !tool.Annotations.ReadOnlyHint) {
			t.Fatal("observe annotation")
		}
		if tool.Name == "computer_act" && (tool.Annotations == nil || tool.Annotations.ReadOnlyHint || tool.Annotations.DestructiveHint == nil || !*tool.Annotations.DestructiveHint) {
			t.Fatal("act annotation")
		}
	}
	if !seen["computer_act"] || !seen["computer_observe"] {
		t.Fatal("missing computer tools")
	}
	_, opened, err := invoke(s, "workspace_open", node.OpenInput{NodeID: n.NodeID, Path: root, Goal: "synthetic desktop regression", OperationID: "open-desktop"})
	if err != nil {
		t.Fatal(err)
	}
	work := opened["work"].(map[string]any)["work_id"].(string)
	observed, meta, err := invoke(s, "computer_observe", node.ComputerObserveInput{WorkID: work})
	if err != nil || observed.IsError {
		t.Fatalf("observe %v %+v", err, meta)
	}
	if !hasDesktopImage(observed, pngData.Bytes()) || meta["work_id"] != work {
		t.Fatal("image or work routing lost", meta)
	}
	x, y := 8.0, 6.0
	in := node.ComputerActInput{WorkID: work, OperationID: "click-once", ObservationID: meta["observation_id"].(string), Actions: []computer.Action{{Type: "click", X: &x, Y: &y}}}
	acted, out, err := invoke(s, "computer_act", in)
	if err != nil || acted.IsError {
		t.Fatalf("act %v %+v", err, out)
	}
	if out["state"] != "input_dispatched" || out["application_effect_verified"] != false || !hasDesktopImage(acted, pngData.Bytes()) {
		t.Fatal("bad dispatch result", out)
	}
	next := out["observation"].(map[string]any)
	if next["work_id"] != work {
		t.Fatal("nested work handle not routed")
	}
	replay, again, err := invoke(s, "computer_act", in)
	if err != nil || replay.IsError {
		t.Fatalf("replay %v %+v", err, again)
	}
	if again["replayed"] != true || again["screenshot_not_replayed"] != true || hasDesktopImage(replay, pngData.Bytes()) || d.calls.Load() != 1 {
		t.Fatal("duplicate input or misleading screenshot", again)
	}
	d.partial.Store(true)
	in.OperationID = "partial-once"
	in.ObservationID = next["observation_id"].(string)
	in.Actions = append(in.Actions, computer.Action{Type: "wait", WaitMS: 1})
	partial, out, err := invoke(s, "computer_act", in)
	if err != nil || partial.IsError || out["state"] != "partial" || out["actions_dispatched"] != float64(1) || out["error"] == nil {
		t.Fatalf("partial evidence lost: %+v %v", out, err)
	}
	_, out, err = invoke(s, "computer_act", in)
	if err != nil || out["replayed"] != true || d.calls.Load() != 2 {
		t.Fatal("partial replay dispatched again", out, err)
	}
	legacy, _, err := invoke(s, "computer_act", map[string]any{"work_id": work, "operation_id": "unsafe-legacy", "display": 0, "actions": []any{map[string]any{"type": "click", "x": 0, "y": 0}}})
	if err == nil && !legacy.IsError {
		t.Fatal("obsolete unbound-coordinate schema accepted")
	}
}
