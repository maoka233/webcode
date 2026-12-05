package gateway_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"webcode/internal/gateway"
	"webcode/internal/node"
	"webcode/internal/transport"
)

func TestGatewayRejectsUnsafeOrAmbiguousConfiguration(t *testing.T) {
	good := gateway.NodeConfig{NodeID: "alpha", InstanceID: "inst_00000000000000000000000000000001", Endpoint: "http://127.0.0.1:12345/mcp", AllowLoopbackHTTP: true}
	for name, change := range map[string]func(*gateway.NodeConfig){
		"no_node": func(c *gateway.NodeConfig) { c.NodeID = "" }, "invalid_node": func(c *gateway.NodeConfig) { c.NodeID = "alpha:beta" }, "no_instance": func(c *gateway.NodeConfig) { c.InstanceID = "" },
		"implicit_http": func(c *gateway.NodeConfig) { c.AllowLoopbackHTTP = false }, "remote_http": func(c *gateway.NodeConfig) { c.Endpoint = "http://192.0.2.1:123/mcp" }, "hostname_http": func(c *gateway.NodeConfig) { c.Endpoint = "http://localhost:123/mcp" },
		"https_no_certificate": func(c *gateway.NodeConfig) { c.Endpoint = "https://node.example/mcp"; c.AllowLoopbackHTTP = false }, "bad_path": func(c *gateway.NodeConfig) { c.Endpoint = "http://127.0.0.1:123/other" }, "userinfo": func(c *gateway.NodeConfig) { c.Endpoint = "http://user:pass@127.0.0.1:123/mcp" }, "query": func(c *gateway.NodeConfig) { c.Endpoint += "?key=x" }, "fragment": func(c *gateway.NodeConfig) { c.Endpoint += "#x" },
	} {
		t.Run(name, func(t *testing.T) {
			entry := good
			change(&entry)
			if g, err := gateway.New(gateway.Config{Nodes: []gateway.NodeConfig{entry}}); err == nil {
				g.Close()
				t.Fatal("invalid configuration accepted")
			}
		})
	}
	for name, c := range map[string]gateway.Config{"no_nodes": {}, "duplicate": {Nodes: []gateway.NodeConfig{good, good}}, "bad_timeout": {Nodes: []gateway.NodeConfig{good}, RequestTimeoutMS: 1}, "too_many": {Nodes: make([]gateway.NodeConfig, 17)}} {
		t.Run(name, func(t *testing.T) {
			if g, err := gateway.New(c); err == nil {
				g.Close()
				t.Fatal("invalid gateway accepted")
			}
		})
	}
}
func TestGatewayProbeBlocksStaleImplementationsAndRedirects(t *testing.T) {
	a := makeNode(t, "alpha", nil)
	for _, mode := range []string{"wrong_context", "missing_identity_headers", "redirect"} {
		t.Run(mode, func(t *testing.T) {
			var writes atomic.Int32
			fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				var body map[string]any
				json.Unmarshal(b, &body)
				w.Header().Set(transport.NodeHeader, "alpha")
				w.Header().Set(transport.InstanceHeader, a.n.InstanceID)
				if mode == "redirect" {
					w.Header().Set("Location", a.http.URL+"/mcp")
					w.WriteHeader(307)
					return
				}
				if mode == "missing_identity_headers" {
					w.Header().Del(transport.InstanceHeader)
				}
				if strings.Contains(string(b), `"name":"write"`) {
					writes.Add(1)
				}
				// Valid JSON-RPC envelope, but intentionally incompatible/misidentified node.
				w.Header().Set("Content-Type", "application/json")
				if body["method"] == "initialize" {
					json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": body["id"], "result": map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "fake", "version": "1"}}})
					return
				}
				if body["method"] == "notifications/initialized" {
					w.WriteHeader(202)
					return
				}
				json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": body["id"], "result": map[string]any{"content": []any{}, "structuredContent": map[string]any{"node_id": "wrong", "instance_id": a.n.InstanceID}}})
			}))
			defer fake.Close()
			cfg := a.config
			cfg.Endpoint = fake.URL + "/mcp"
			g, err := gateway.New(gateway.Config{Nodes: []gateway.NodeConfig{cfg}, RequestTimeoutMS: 1000})
			if err != nil {
				t.Fatal(err)
			}
			defer g.Close()
			handle := gateway.Handle("alpha", a.n.InstanceID, "work_00000000000000000000000000000001")
			if _, err = g.Write(context.Background(), node.WriteInput{WorkID: handle, OperationID: "never", Path: "bad", Content: "bad"}); err == nil {
				t.Fatal("incompatible node accepted")
			}
			if writes.Load() != 0 {
				t.Fatal("write forwarded before node identity was confirmed")
			}
		})
	}
}
func TestGatewayDiscoveryIsBoundedAndReturnsPartialHealth(t *testing.T) {
	a := makeNode(t, "alpha", nil)
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(time.Second):
			w.WriteHeader(503)
		}
	}))
	defer slow.Close()
	slowConfig := a.config
	slowConfig.NodeID = "slow"
	slowConfig.InstanceID = "inst_00000000000000000000000000000001"
	slowConfig.Endpoint = slow.URL + "/mcp"
	g, err := gateway.New(gateway.Config{Nodes: []gateway.NodeConfig{a.config, slowConfig}, RequestTimeoutMS: 250})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	begin := time.Now()
	out, err := g.Context(context.Background(), node.ContextInput{})
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(begin) > 2*time.Second {
		t.Fatal("unbounded discovery")
	}
	nodes := out["nodes"].([]node.Result)
	if nodes[0]["status"] != "ready" || nodes[1]["status"] != "unavailable" {
		t.Fatal(out)
	}
}
