package gateway_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"webcode/internal/gateway"
	"webcode/internal/transport"
)

type traceTransport struct {
	base http.RoundTripper
	id   string
}

func (t traceTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c := r.Clone(r.Context())
	c.Header = r.Header.Clone()
	c.Header.Set(transport.RequestHeader, t.id)
	return t.base.RoundTrip(c)
}
func TestGatewayPropagatesTraceWithoutCredentials(t *testing.T) {
	a := makeNode(t, "alpha", nil)
	const trace = "0123456789abcdef0123456789abcdef"
	var mu sync.Mutex
	var traces []string
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		var req struct {
			Method string `json:"method"`
		}
		json.Unmarshal(body, &req)
		if req.Method == "tools/call" {
			mu.Lock()
			traces = append(traces, r.Header.Get(transport.RequestHeader))
			mu.Unlock()
		}
		transport.Handler(a.n).ServeHTTP(w, r)
	}))
	defer h.Close()
	cfg := a.config
	cfg.Endpoint = h.URL + "/mcp"
	g, err := gateway.New(gateway.Config{Nodes: []gateway.NodeConfig{cfg}})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	front := httptest.NewServer(transport.HTTPHandler(g, transport.HTTPOptions{Gateway: true}))
	defer front.Close()
	s := connect(t, front.URL+"/mcp", &http.Client{Transport: traceTransport{base: http.DefaultTransport, id: trace}})
	call(t, s, "context", map[string]any{"node_id": "alpha"})
	mu.Lock()
	defer mu.Unlock()
	if len(traces) == 0 {
		t.Fatal("no node call observed")
	}
	for _, id := range traces {
		if id != trace {
			t.Fatalf("trace lost: %q", id)
		}
	}
}
