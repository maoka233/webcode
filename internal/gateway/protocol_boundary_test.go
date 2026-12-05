package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"webcode/internal/node"
	"webcode/internal/transport"
)

const boundaryModern = "2026-07-28"
const boundaryLegacy = "2025-11-25"

type boundaryCallKey struct{}

// Only wire metadata is retained, never credentials, bodies or session IDs.
type boundaryWire struct {
	RequestID, Node, Method, Tool, HeaderVersion, MetaVersion, InitVersion, MethodHeader, NameHeader string
	Meta, CapsObject, ClientInfo, Session, ArgumentsMeta                                             bool
	Status                                                                                           int
}
type boundaryRecorder struct {
	sync.Mutex
	entries []boundaryWire
}

func (r *boundaryRecorder) add(v boundaryWire) {
	r.Lock()
	defer r.Unlock()
	r.entries = append(r.entries, v)
}
func (r *boundaryRecorder) forID(id string) []boundaryWire {
	r.Lock()
	defer r.Unlock()
	var out []boundaryWire
	for _, v := range r.entries {
		if v.RequestID == id {
			out = append(out, v)
		}
	}
	return out
}
func boundaryInspect(req *http.Request) (boundaryWire, error) {
	v := boundaryWire{RequestID: req.Header.Get(transport.RequestHeader), Node: req.Header.Get(transport.NodeHeader), HeaderVersion: req.Header.Get("Mcp-Protocol-Version"), MethodHeader: req.Header.Get("Mcp-Method"), NameHeader: req.Header.Get("Mcp-Name"), Session: req.Header.Get("Mcp-Session-Id") != ""}
	if req.Body == nil {
		return v, nil
	}
	b, e := io.ReadAll(req.Body)
	if e != nil {
		return v, e
	}
	req.Body.Close()
	req.Body = io.NopCloser(bytes.NewReader(b))
	if len(b) == 0 {
		return v, nil
	}
	var m struct {
		Method string
		Params struct {
			Name            string
			ProtocolVersion string
			Meta            map[string]json.RawMessage `json:"_meta"`
			Arguments       map[string]json.RawMessage
		}
	}
	if e = json.Unmarshal(b, &m); e != nil {
		return v, e
	}
	v.Method = m.Method
	v.Tool = m.Params.Name
	v.InitVersion = m.Params.ProtocolVersion
	v.Meta = m.Params.Meta != nil
	_ = json.Unmarshal(m.Params.Meta[mcp.MetaKeyProtocolVersion], &v.MetaVersion)
	var caps map[string]json.RawMessage
	v.CapsObject = json.Unmarshal(m.Params.Meta[mcp.MetaKeyClientCapabilities], &caps) == nil && caps != nil
	_, v.ClientInfo = m.Params.Meta[mcp.MetaKeyClientInfo]
	_, v.ArgumentsMeta = m.Params.Arguments["_meta"]
	return v, nil
}

type boundaryRoundTrip func(*http.Request) (*http.Response, error)

func (f boundaryRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type boundaryFixture struct {
	id, instance string
	server       *httptest.Server
	handlerMu    sync.RWMutex
	handler      http.Handler
	callsMu      sync.Mutex
	calls        map[string]map[string]int
	rec          boundaryRecorder
	failDiscover atomic.Int32
	failTool     atomic.Int32
	delayTool    atomic.Bool
	started      chan struct{}
}

func newBoundaryFixture(t *testing.T, id string, stateful bool, number int) *boundaryFixture {
	t.Helper()
	f := &boundaryFixture{id: id, instance: fmt.Sprintf("inst_%032x", number), calls: map[string]map[string]int{}, started: make(chan struct{}, 1)}
	f.restart(stateful)
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(transport.NodeHeader, f.id)
		w.Header().Set(transport.InstanceHeader, f.instance)
		f.handlerMu.RLock()
		h := f.handler
		f.handlerMu.RUnlock()
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(f.server.Close)
	return f
}

// Replace only an isolated handler; no production service or business state.
func (f *boundaryFixture) restart(stateful bool) {
	s := mcp.NewServer(&mcp.Implementation{Name: "boundary-mock", Version: "1"}, nil)
	for _, tool := range []string{"context", "read"} {
		s.AddTool(&mcp.Tool{Name: tool, InputSchema: json.RawMessage(`{"type":"object","additionalProperties":true}`)}, func(ctx context.Context, r *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			id := r.Extra.Header.Get(transport.RequestHeader)
			name := r.Params.Name
			f.callsMu.Lock()
			if f.calls[id] == nil {
				f.calls[id] = map[string]int{}
			}
			f.calls[id][name]++
			f.callsMu.Unlock()
			if name == "read" && f.delayTool.Load() {
				select {
				case f.started <- struct{}{}:
				default:
				}
				<-ctx.Done()
				return nil, ctx.Err()
			}
			out := map[string]any{"node_id": f.id, "instance_id": f.instance, "fixture": true}
			return &mcp.CallToolResult{StructuredContent: out, Content: []mcp.Content{&mcp.TextContent{Text: "fixture"}}}, nil
		})
	}
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, &mcp.StreamableHTTPOptions{Stateless: !stateful, JSONResponse: true, PropagateRequestCancellation: true})
	f.handlerMu.Lock()
	f.handler = h
	f.handlerMu.Unlock()
}
func (f *boundaryFixture) config() NodeConfig {
	return NodeConfig{NodeID: f.id, InstanceID: f.instance, Endpoint: f.server.URL + "/mcp", AllowLoopbackHTTP: true}
}
func (f *boundaryFixture) attach(g *Gateway) {
	pt := g.peers[f.id].client.Transport.(*pinnedTransport)
	base := pt.base
	pt.base = boundaryRoundTrip(func(r *http.Request) (*http.Response, error) {
		v, e := boundaryInspect(r)
		if e != nil {
			return nil, e
		}
		if v.Method == "server/discover" && f.failDiscover.CompareAndSwap(1, 0) {
			v.Status = 503
			f.rec.add(v)
			return &http.Response{StatusCode: 503, Header: http.Header{"Content-Type": []string{"text/plain"}}, Body: io.NopCloser(strings.NewReader("isolated discover failure")), Request: r}, nil
		}
		resp, e := base.RoundTrip(r)
		if resp != nil {
			v.Status = resp.StatusCode
		}
		f.rec.add(v)
		if e == nil && v.Method == "tools/call" && v.Tool == "read" && f.failTool.CompareAndSwap(1, 0) {
			resp.Body.Close()
			return nil, errors.New("isolated response loss after tool execution")
		}
		return resp, e
	})
}
func (f *boundaryFixture) count(id, tool string) int {
	f.callsMu.Lock()
	defer f.callsMu.Unlock()
	return f.calls[id][tool]
}

type boundaryRig struct {
	g       *Gateway
	front   *httptest.Server
	session *mcp.ClientSession
	seq     atomic.Int64
}

func newBoundaryRig(t *testing.T, legacyInbound bool, fs ...*boundaryFixture) *boundaryRig {
	t.Helper()
	cfg := Config{RequestTimeoutMS: 3000}
	for _, f := range fs {
		cfg.Nodes = append(cfg.Nodes, f.config())
	}
	g, e := New(cfg)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { g.Close() })
	for _, f := range fs {
		f.attach(g)
	}
	front := httptest.NewServer(transport.HTTPHandler(g, transport.HTTPOptions{Gateway: true}))
	t.Cleanup(front.Close)
	hc := &http.Client{Transport: boundaryRoundTrip(func(r *http.Request) (*http.Response, error) {
		c := r.Clone(r.Context())
		c.Header = r.Header.Clone()
		if id, ok := r.Context().Value(boundaryCallKey{}).(string); ok {
			c.Header.Set(transport.RequestHeader, id)
		}
		return http.DefaultTransport.RoundTrip(c)
	})}
	c := mcp.NewClient(&mcp.Implementation{Name: "boundary-client", Version: "1"}, nil)
	pv := boundaryModern
	if legacyInbound {
		pv = boundaryLegacy
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s, e := c.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: front.URL + "/mcp", HTTPClient: hc, DisableStandaloneSSE: true, MaxRetries: -1}, &mcp.ClientSessionOptions{ProtocolVersion: pv})
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { s.Close() })
	return &boundaryRig{g: g, front: front, session: s}
}
func (r *boundaryRig) call(ctx context.Context, f *boundaryFixture, tool string) (string, error) {
	id := fmt.Sprintf("%032x", r.seq.Add(1))
	ctx = context.WithValue(ctx, boundaryCallKey{}, id)
	args := map[string]any{"node_id": f.id, "detail": "compact"}
	if tool == "read" {
		args = map[string]any{"work_id": Handle(f.id, f.instance, "work_00000000000000000000000000000001"), "path": "mock-only.txt"}
	}
	out, e := r.session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
	if e != nil {
		return id, e
	}
	if out.IsError {
		return id, errors.New("gateway returned tool error")
	}
	return id, nil
}
func boundaryCheck(t *testing.T, f *boundaryFixture, id string, wantLegacy bool, readCount int) {
	t.Helper()
	seen := f.rec.forID(id)
	if len(seen) == 0 {
		t.Fatalf("node=%s request_id=%s: no outbound HTTP", f.id, id)
	}
	tools := 0
	for _, v := range seen {
		if v.Node != f.id || v.ArgumentsMeta {
			t.Fatalf("node=%s request_id=%s method=%s: routing/arguments metadata invalid", f.id, id, v.Method)
		}
		if v.HeaderVersion >= boundaryModern {
			if !v.Meta || v.MetaVersion != v.HeaderVersion || !v.CapsObject || !v.ClientInfo || v.Session {
				t.Fatalf("node=%s request_id=%s method=%s: header=%s meta=%s caps=%t session=%t", f.id, id, v.Method, v.HeaderVersion, v.MetaVersion, v.CapsObject, v.Session)
			}
			if v.Method != "" && v.MethodHeader != v.Method {
				t.Fatal("Mcp-Method mismatch")
			}
			if v.Tool != "" && v.NameHeader != v.Tool {
				t.Fatal("Mcp-Name mismatch")
			}
		}
		if v.Method == "initialize" && (v.InitVersion != boundaryLegacy || v.Meta || (v.HeaderVersion != "" && v.HeaderVersion != boundaryLegacy)) {
			t.Fatalf("request_id=%s invalid legacy initialize header=%s body_version=%s", id, v.HeaderVersion, v.InitVersion)
		}
		if v.Method == "tools/call" {
			tools++
			expected := boundaryModern
			if wantLegacy {
				expected = boundaryLegacy
			}
			if v.HeaderVersion != expected {
				t.Fatalf("request_id=%s tool=%s version=%s want=%s", id, v.Tool, v.HeaderVersion, expected)
			}
		}
	}
	if tools != 1+readCount || f.count(id, "context") != 1 || f.count(id, "read") != readCount {
		t.Fatalf("request_id=%s tool duplicated/lost: wire=%d context=%d read=%d", id, tools, f.count(id, "context"), f.count(id, "read"))
	}
}

func TestGatewayProtocolBoundaryColdHotFallback(t *testing.T) {
	for _, legacyInbound := range []bool{false, true} {
		t.Run("legacy_inbound_"+strconv.FormatBool(legacyInbound), func(t *testing.T) {
			f := newBoundaryFixture(t, "alpha", false, 1)
			r := newBoundaryRig(t, legacyInbound, f)
			for i := 0; i < 6; i++ {
				fallback := i == 2 || i == 4
				if fallback {
					f.failDiscover.Store(1)
				}
				tool := "context"
				n := 0
				if i >= 3 {
					tool = "read"
					n = 1
				}
				id, e := r.call(context.Background(), f, tool)
				if e != nil {
					t.Fatalf("case=%d request_id=%s: %v", i, id, e)
				}
				boundaryCheck(t, f, id, fallback, n)
				discover := 0
				for _, v := range f.rec.forID(id) {
					if v.Method == "server/discover" {
						discover++
					}
				}
				if discover != 1 {
					t.Fatalf("request_id=%s discover attempts=%d", id, discover)
				}
			}
		})
	}
}
func TestGatewayProtocolBoundaryStatefulAndRestart(t *testing.T) {
	f := newBoundaryFixture(t, "alpha", true, 1)
	r := newBoundaryRig(t, false, f)
	id, e := r.call(context.Background(), f, "read")
	if e != nil {
		t.Fatal(e)
	}
	boundaryCheck(t, f, id, true, 1)
	hasSession := false
	for _, v := range f.rec.forID(id) {
		if v.Method == "tools/call" {
			hasSession = v.Session
		}
	}
	if !hasSession {
		t.Fatal("legacy stateful session path not exercised")
	}
	// Same endpoint, new server and protocol capabilities; no retained MCP session.
	f.restart(false)
	r.g.peers[f.id].base.CloseIdleConnections()
	id, e = r.call(context.Background(), f, "read")
	if e != nil {
		t.Fatal(e)
	}
	boundaryCheck(t, f, id, false, 1)
	f.failDiscover.Store(1)
	id, e = r.call(context.Background(), f, "read")
	if e != nil {
		t.Fatal(e)
	}
	boundaryCheck(t, f, id, true, 1)
	id, e = r.call(context.Background(), f, "read")
	if e != nil {
		t.Fatal(e)
	}
	boundaryCheck(t, f, id, false, 1)
}
func TestGatewayProtocolBoundaryConcurrentNodes(t *testing.T) {
	a := newBoundaryFixture(t, "alpha", false, 1)
	b := newBoundaryFixture(t, "beta", true, 2)
	r := newBoundaryRig(t, false, a, b)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			f := a
			old := false
			if i%2 == 1 {
				f = b
				old = true
			}
			id, e := r.call(context.Background(), f, "read")
			if e != nil {
				t.Errorf("request_id=%s: %v", id, e)
				return
			}
			boundaryCheck(t, f, id, old, 1)
		}(i)
	}
	wg.Wait()
}
func TestGatewayProtocolBoundaryNeverReplaysTool(t *testing.T) {
	f := newBoundaryFixture(t, "alpha", false, 1)
	r := newBoundaryRig(t, false, f)
	f.failDiscover.Store(1)
	f.failTool.Store(1)
	id, e := r.call(context.Background(), f, "read")
	if e == nil {
		t.Fatal("response loss must remain an error")
	}
	boundaryCheck(t, f, id, true, 1)
	// A later user request has a different trace and is the only next execution.
	next, e := r.call(context.Background(), f, "read")
	if e != nil {
		t.Fatal(e)
	}
	boundaryCheck(t, f, next, false, 1)
	if f.count(id, "read") != 1 {
		t.Fatal("previous tool replayed after recovery")
	}
}
func TestGatewayProtocolBoundaryCancelledCall(t *testing.T) {
	f := newBoundaryFixture(t, "alpha", false, 1)
	r := newBoundaryRig(t, false, f)
	f.delayTool.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, e := r.call(ctx, f, "read"); done <- e }()
	select {
	case <-f.started:
	case <-time.After(2 * time.Second):
		t.Fatal("mock call did not start")
	}
	cancel()
	select {
	case e := <-done:
		if e == nil {
			t.Fatal("cancelled call succeeded")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("outbound cancellation was detached")
	}
}

// Ensure these tests exercise the actual gateway route, not a replica of invoke.
var _ transport.Backend = (*Gateway)(nil)
var _ = node.ContextInput{}
