package gateway_test

import (
	"context"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
	"webcode/internal/computer"
	"webcode/internal/gateway"
	"webcode/internal/node"
	"webcode/internal/transport"
)

type timedComputerBackend struct {
	transport.Backend
	calls atomic.Int32
	wait  time.Duration
}

func (b *timedComputerBackend) ComputerAct(ctx context.Context, in node.ComputerActInput) (node.Result, error) {
	b.calls.Add(1)
	select {
	case <-time.After(b.wait):
		return node.Result{"state": "fixture_complete", "work_id": in.WorkID}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
func TestCustomHoldGatewayTransportDeadlineAndCancellation(t *testing.T) {
	a := makeNode(t, "holdtime", nil)
	b := &timedComputerBackend{Backend: a.n, wait: 500 * time.Millisecond}
	srv := httptest.NewServer(transport.HTTPHandler(b, transport.HTTPOptions{NodeID: a.n.NodeID, InstanceID: a.n.InstanceID}))
	defer srv.Close()
	cfg := a.config
	cfg.Endpoint = srv.URL + "/mcp"
	g, err := gateway.New(gateway.Config{Nodes: []gateway.NodeConfig{cfg}, RequestTimeoutMS: 250})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	ms := 800
	x := 1.0
	in := node.ComputerActInput{Backend: "native", WorkID: gateway.Handle(a.n.NodeID, a.n.InstanceID, "work_00000000000000000000000000000001"), Actions: []computer.Action{{Type: "long_press", X: &x, Y: &x, HoldMS: &ms}}}
	out, err := g.ComputerAct(context.Background(), in)
	if err != nil || out["state"] != "fixture_complete" {
		t.Fatal("old HTTP timeout still truncates valid hold", out, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err = g.ComputerAct(ctx, in); err == nil || time.Since(start) > 450*time.Millisecond {
		t.Fatal("caller cancellation was ignored", err)
	}
	// The same endpoint's unrelated operation still uses the original 250ms cap.
	in.Actions[0].Type = "click"
	in.Actions[0].HoldMS = nil
	start = time.Now()
	if _, err = g.ComputerAct(context.Background(), in); err == nil || time.Since(start) > 450*time.Millisecond {
		t.Fatal("ordinary timeout changed", err)
	}
	if b.calls.Load() != 3 {
		t.Fatal("unexpected automatic retry", b.calls.Load())
	}
}
