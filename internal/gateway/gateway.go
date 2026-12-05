// Package gateway routes a fixed tool contract to explicit standard MCP nodes.
// It never owns jobs, stores a current directory, or forwards user bearer tokens.
package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"webcode/internal/computer"
	"webcode/internal/node"
	"webcode/internal/security"
	"webcode/internal/transport"
)

type Config struct {
	Nodes            []NodeConfig `json:"nodes"`
	RequestTimeoutMS int          `json:"request_timeout_ms,omitempty"`
}
type NodeConfig struct {
	NodeID     string `json:"node_id"`
	InstanceID string `json:"instance_id"`
	Endpoint   string `json:"endpoint"`
	// LoopbackEndpoint changes only the socket destination; Endpoint remains the
	// canonical node authority for Host and the dedicated credential contract.
	LoopbackEndpoint  string                    `json:"loopback_endpoint,omitempty"`
	TLS               *security.TLSClientConfig `json:"tls,omitempty"`
	HTTPSAuth         *HTTPSAuthConfig          `json:"https_auth,omitempty"`
	AllowLoopbackHTTP bool                      `json:"allow_loopback_http,omitempty"`
}
type peer struct {
	config NodeConfig
	client *http.Client
	base   *http.Transport
}
type Gateway struct {
	peers   map[string]*peer
	order   []string
	timeout time.Duration
}

var nodePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
var instancePattern = regexp.MustCompile(`^inst_[0-9a-f]{32}$`)
var workPattern = regexp.MustCompile(`^work_[0-9a-f]{32}$`)

func fault(code, message string, retryable bool) error {
	return &node.Fault{Code: code, Message: message, Retryable: retryable}
}
func New(c Config) (*Gateway, error) {
	if len(c.Nodes) == 0 || len(c.Nodes) > 16 {
		return nil, errors.New("gateway requires 1-16 explicit nodes")
	}
	if c.RequestTimeoutMS == 0 {
		c.RequestTimeoutMS = 20000
	}
	if c.RequestTimeoutMS < 100 || c.RequestTimeoutMS > 60000 {
		return nil, errors.New("request_timeout_ms must be 100-60000")
	}
	g := &Gateway{peers: map[string]*peer{}, timeout: time.Duration(c.RequestTimeoutMS) * time.Millisecond}
	seenInstance := map[string]bool{}
	seenEndpoint := map[string]bool{}
	for _, entry := range c.Nodes {
		if !nodePattern.MatchString(entry.NodeID) || !instancePattern.MatchString(entry.InstanceID) {
			g.Close()
			return nil, errors.New("node_id or instance_id has invalid format; obtain the instance ID from the node identity command")
		}
		if g.peers[entry.NodeID] != nil || seenInstance[entry.InstanceID] || seenEndpoint[entry.Endpoint] {
			g.Close()
			return nil, errors.New("duplicate node, instance or endpoint")
		}
		u, err := url.Parse(entry.Endpoint)
		if err != nil || u.User != nil || u.Host == "" || u.Path != "/mcp" || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
			g.Close()
			return nil, errors.New("node endpoint must be a canonical absolute /mcp URL")
		}
		var loopbackEndpoint *url.URL
		if entry.LoopbackEndpoint != "" {
			if u.Scheme != "https" || entry.AllowLoopbackHTTP || entry.TLS != nil || entry.HTTPSAuth == nil || entry.HTTPSAuth.CAFile != "" || entry.HTTPSAuth.Access != nil {
				g.Close()
				return nil, errors.New("loopback endpoint requires a canonical HTTPS node with only a dedicated node token")
			}
			loopbackEndpoint, err = security.LoopbackHTTPURL(entry.LoopbackEndpoint, u.Path)
			if err != nil {
				g.Close()
				return nil, fmt.Errorf("node %s loopback endpoint: %w", entry.NodeID, err)
			}
		}
		tr := &http.Transport{Proxy: http.ProxyFromEnvironment, DialContext: (&net.Dialer{Timeout: 3 * time.Second, KeepAlive: 30 * time.Second}).DialContext, TLSHandshakeTimeout: 5 * time.Second, ResponseHeaderTimeout: g.timeout, MaxIdleConnsPerHost: 8, MaxConnsPerHost: 16, IdleConnTimeout: 30 * time.Second, MaxResponseHeaderBytes: 32768}
		if loopbackEndpoint != nil {
			// A local node must not depend on process-wide HTTP proxy settings.
			tr.Proxy = nil
		}
		var credentials *httpsCredentials
		switch u.Scheme {
		case "https":
			if entry.AllowLoopbackHTTP || (entry.TLS == nil) == (entry.HTTPSAuth == nil) {
				g.Close()
				return nil, errors.New("HTTPS nodes require exactly one of tls (mTLS) or https_auth (dedicated node credential)")
			}
			if entry.TLS != nil {
				tr.TLSClientConfig, err = security.ClientTLS(*entry.TLS)
			} else {
				tr.TLSClientConfig, credentials, err = loadHTTPSAuth(entry.HTTPSAuth)
			}
			if err != nil {
				g.Close()
				return nil, fmt.Errorf("node %s TLS: %w", entry.NodeID, err)
			}
		case "http":
			ip := net.ParseIP(u.Hostname())
			if !entry.AllowLoopbackHTTP || ip == nil || !ip.IsLoopback() || entry.TLS != nil || entry.HTTPSAuth != nil {
				g.Close()
				return nil, errors.New("plaintext node transport requires explicit allow_loopback_http and a literal loopback IP")
			}
		default:
			g.Close()
			return nil, errors.New("node transport must be HTTPS with mutual TLS, or explicitly local development HTTP")
		}
		p := &peer{config: entry, base: tr}
		p.client = &http.Client{Transport: &pinnedTransport{base: tr, nodeID: entry.NodeID, instanceID: entry.InstanceID, credentials: credentials, loopbackEndpoint: loopbackEndpoint, canonicalHost: u.Host}, Timeout: g.timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("node redirects are not allowed") }}
		g.peers[entry.NodeID] = p
		g.order = append(g.order, entry.NodeID)
		seenInstance[entry.InstanceID] = true
		seenEndpoint[entry.Endpoint] = true
	}
	return g, nil
}
func (g *Gateway) Close() error {
	for _, p := range g.peers {
		p.base.CloseIdleConnections()
	}
	return nil
}

// Routed IDs are selectors, not credentials. Access is gated by the gateway's
// single-owner authentication and the node's separate mutual TLS identity.
func Handle(nodeID, instanceID, workID string) string {
	return "rn1:" + nodeID + ":" + instanceID + ":" + workID
}
func (g *Gateway) route(handle string) (*peer, string, error) {
	if len(handle) > 160 {
		return nil, "", fault("invalid_work_handle", "use the full routed work_id returned by this gateway", false)
	}
	parts := strings.Split(handle, ":")
	if len(parts) != 4 || parts[0] != "rn1" || !nodePattern.MatchString(parts[1]) || !instancePattern.MatchString(parts[2]) || !workPattern.MatchString(parts[3]) {
		return nil, "", fault("invalid_work_handle", "use the full routed work_id returned by this gateway, not a local work_id", false)
	}
	p := g.peers[parts[1]]
	if p == nil {
		return nil, "", fault("node_not_registered", "the work's node is not registered; no fallback node was selected", false)
	}
	if p.config.InstanceID != parts[2] {
		return nil, "", fault("node_instance_mismatch", "work belongs to a different persisted node instance; do not retarget it", false)
	}
	return p, parts[3], nil
}

type pinnedTransport struct {
	base               http.RoundTripper
	nodeID, instanceID string
	credentials        *httpsCredentials
	loopbackEndpoint   *url.URL
	canonicalHost      string
}

func (p *pinnedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c := r.Clone(r.Context())
	c.Header = r.Header.Clone()
	if p.loopbackEndpoint != nil {
		if c.URL.Scheme != "https" || c.URL.Host != p.canonicalHost || c.URL.Path != p.loopbackEndpoint.Path || c.URL.RawPath != "" {
			return nil, errors.New("loopback request must keep its canonical node endpoint")
		}
		u := *c.URL
		u.Scheme, u.Host = p.loopbackEndpoint.Scheme, p.loopbackEndpoint.Host
		c.URL = &u
		c.Host = p.canonicalHost
	}
	// The outgoing SDK client creates its own request. Defense in depth forbids
	// propagating browser credentials even if another caller later adds headers.
	for _, name := range []string{"Authorization", "Cookie", "Proxy-Authorization", "Referer", security.NodeCredentialHeader, "CF-Access-Client-Id", "CF-Access-Client-Secret", "Cf-Access-Jwt-Assertion"} {
		c.Header.Del(name)
	}
	if p.credentials != nil {
		p.credentials.node.Authorize(c.Header)
		if p.credentials.accessID != "" {
			c.Header.Set("CF-Access-Client-Id", p.credentials.accessID)
			c.Header.Set("CF-Access-Client-Secret", p.credentials.accessSecret)
		}
	}
	c.Header.Set(transport.InstanceHeader, p.instanceID)
	c.Header.Set(transport.NodeHeader, p.nodeID)
	if id := gatewayRequestID(r.Context()); id != "" {
		c.Header.Set(transport.RequestHeader, id)
	}
	response, err := p.base.RoundTrip(c)
	if err != nil {
		return nil, err
	}
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		response.Body.Close()
		return nil, fault("node_redirect_rejected", "configured node tried to redirect the request", false)
	}
	if response.StatusCode == 401 || response.StatusCode == 403 {
		response.Body.Close()
		return nil, fault("node_authentication_failed", "node or Cloudflare Access rejected the dedicated gateway credential; check the configured credential files and policy", false)
	}
	if response.StatusCode >= 400 && response.StatusCode != 409 {
		response.Body.Close()
		return nil, fault("node_http_error", fmt.Sprintf("node HTTP endpoint returned status %d; no automatic retry", response.StatusCode), false)
	}
	if response.StatusCode == 409 || response.Header.Get(transport.InstanceHeader) != p.instanceID || response.Header.Get(transport.NodeHeader) != p.nodeID {
		response.Body.Close()
		return nil, fault("node_instance_mismatch", "node did not confirm the configured identity on this request", false)
	}
	response.Body = &boundedBody{ReadCloser: response.Body, remaining: 12 << 20}
	return response, nil
}

type boundedBody struct {
	io.ReadCloser
	remaining int64
}

func (b *boundedBody) Read(p []byte) (int, error) {
	if b.remaining == 0 {
		var v [1]byte
		n, e := b.ReadCloser.Read(v[:])
		if n != 0 {
			return 0, errors.New("node response exceeds 12 MiB")
		}
		return 0, e
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	n, e := b.ReadCloser.Read(p)
	b.remaining -= int64(n)
	return n, e
}
func decode(r *mcp.CallToolResult) (node.Result, error) {
	if r == nil {
		return nil, fault("invalid_node_result", "node returned no result", false)
	}
	data, err := json.Marshal(r.StructuredContent)
	if err != nil {
		return nil, err
	}
	var out node.Result
	if string(data) == "null" {
		for _, content := range r.Content {
			if text, ok := content.(*mcp.TextContent); ok {
				data = []byte(text.Text)
				break
			}
		}
	}
	if json.Unmarshal(data, &out) != nil || out == nil {
		return nil, fault("invalid_node_result", "node result was not a structured object", false)
	}
	if r.IsError {
		if raw, ok := out["error"]; ok {
			b, _ := json.Marshal(raw)
			var f node.Fault
			if json.Unmarshal(b, &f) == nil && f.Code != "" {
				return nil, &f
			}
		}
		return nil, fault("node_tool_error", "node reported a tool error without a valid fault object", false)
	}
	for _, content := range r.Content {
		if image, ok := content.(*mcp.ImageContent); ok {
			out["_image"] = image.Data
			out["mime_type"] = image.MIMEType
			break
		}
	}
	return out, nil
}
func rewrite(v any, p *peer) {
	switch value := v.(type) {
	case map[string]any:
		for k, x := range value {
			if k == "work_id" {
				if s, ok := x.(string); ok && workPattern.MatchString(s) {
					value[k] = Handle(p.config.NodeID, p.config.InstanceID, s)
				}
			} else if k == "query" {
				if text, ok := x.(string); ok {
					selector, selected, err := node.ParseContextSelector(text)
					if err == nil && selected && selector.Kind == "work" && workPattern.MatchString(selector.ID) {
						selector.ID = Handle(p.config.NodeID, p.config.InstanceID, selector.ID)
						value[k] = selector.Query()
					}
				}
			} else {
				rewrite(x, p)
			}
		}
	case []any:
		for _, x := range value {
			rewrite(x, p)
		}
	}
}
func (g *Gateway) invocationTimeout(name string, args any) time.Duration {
	if name != "computer_act" {
		return g.timeout
	}
	b, err := json.Marshal(args)
	if err != nil || len(b) > 64<<10 {
		return g.timeout
	}
	var in computer.ActInput
	if json.Unmarshal(b, &in) != nil {
		return g.timeout
	}
	return g.timeout + computer.ExtraMouseHoldTime(in)
}
func (g *Gateway) invoke(ctx context.Context, p *peer, name string, args any) (node.Result, error) {
	ctx = outboundMCPContext(ctx)
	timeout := g.invocationTimeout(name, args)
	httpClient := p.client
	if timeout > g.timeout {
		// Only an explicit valid timed mouse hold gets an extended transport budget.
		// Keep shared peer configuration and every ordinary call unchanged.
		tr := p.base.Clone()
		tr.ResponseHeaderTimeout = timeout
		defer tr.CloseIdleConnections()
		pinned := *(p.client.Transport.(*pinnedTransport))
		pinned.base = tr
		c := *p.client
		c.Transport = &pinned
		c.Timeout = timeout
		httpClient = &c
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	slog.Info("gateway.dispatch", "request_id", gatewayRequestID(ctx), "node_id", p.config.NodeID, "tool", name)
	session, err := connectMCPBeforeTools(ctx, p.config.NodeID, func(connectCtx context.Context) (*mcp.ClientSession, error) {
		client := mcp.NewClient(&mcp.Implementation{Name: "webcode-gateway", Version: node.Version}, nil)
		return client.Connect(connectCtx, &mcp.StreamableClientTransport{Endpoint: p.config.Endpoint, HTTPClient: httpClient, DisableStandaloneSSE: true, MaxRetries: -1, MaxEventSize: 12 << 20}, nil)
	})
	wrap := func(e error) error {
		var f *node.Fault
		if errors.As(e, &f) {
			return f
		}
		// Network failure does not prove that a side effect did not run. No automatic
		// resend: same operation_id or job_read is the only supported recovery path.
		slog.Warn("gateway.transport_error", "request_id", gatewayRequestID(ctx), "node_id", p.config.NodeID, "tool", name, "error", e)
		return fault("node_transport_error", "node request was not confirmed; inspect the original job or retry with the SAME operation_id, never assume it did not run", true)
	}
	if err != nil {
		return nil, wrap(err)
	}
	defer session.Close()
	call := func(tool string, input any) (node.Result, error) {
		r, e := session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: input})
		if e != nil {
			return nil, wrap(e)
		}
		out, err := decode(r)
		var f *node.Fault
		if errors.As(err, &f) {
			// Recovery arguments in faults need the same pinned handles as results.
			rewrite(f.Details, p)
		}
		return out, err
	}
	// A fresh read-only probe confirms the pinned implementation before forwarding
	// writes; per-request headers protect the later call from replacement races.
	probeArgs := any(node.ContextInput{NodeID: p.config.NodeID})
	if name == "context" {
		probeArgs = args
	}
	out, err := call("context", probeArgs)
	if err != nil {
		return nil, err
	}
	if out["node_id"] != p.config.NodeID || out["instance_id"] != p.config.InstanceID {
		return nil, fault("node_instance_mismatch", "configured node identity does not match context", false)
	}
	if name != "context" {
		out, err = call(name, args)
		if err != nil {
			return nil, err
		}
	}
	rewrite(out, p)
	slog.Info("gateway.result", "request_id", gatewayRequestID(ctx), "node_id", p.config.NodeID, "tool", name, "duration_ms", time.Since(start).Milliseconds())
	return out, nil
}
func (g *Gateway) Context(ctx context.Context, in node.ContextInput) (node.Result, error) {
	// One overall budget, not a full timeout multiplied by the number of waves.
	ctx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()
	selector, selected, err := node.ParseContextSelector(in.Query)
	if err != nil {
		return nil, err
	}
	if selected && selector.Kind == "work" {
		p, local, err := g.route(selector.ID)
		if err != nil {
			return nil, err
		}
		if in.NodeID != "" && in.NodeID != p.config.NodeID {
			return nil, fault("node_mismatch", "node_id contradicts routed work_id", false)
		}
		selector.ID = local
		in.Query, in.NodeID = selector.Query(), p.config.NodeID
		return g.invoke(ctx, p, "context", in)
	}
	if selected && in.NodeID == "" {
		return nil, fault("node_required", "operation/job recovery through a gateway requires an explicit node_id", false)
	}
	if in.NodeID != "" {
		p := g.peers[in.NodeID]
		if p == nil {
			return nil, fault("node_not_registered", "unknown explicit node_id", false)
		}
		return g.invoke(ctx, p, "context", in)
	}
	results := make([]node.Result, len(g.order))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for i, id := range g.order {
		wg.Add(1)
		go func(i int, p *peer) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results[i] = node.Result{"node_id": p.config.NodeID, "status": "unavailable", "error": node.ErrorResult(ctx.Err())["error"]}
				return
			}
			out, err := g.invoke(ctx, p, "context", node.ContextInput{Query: in.Query, NodeID: p.config.NodeID})
			entry := node.Result{"node_id": p.config.NodeID, "instance_id": p.config.InstanceID, "status": "ready"}
			if err != nil {
				entry["status"] = "unavailable"
				entry["error"] = node.ErrorResult(err)["error"]
			} else {
				// Broad discovery is compact; select node_id to retrieve its complete bounded context.
				for key, limit := range map[string]int{"works": 10, "recent_jobs": 5, "writer_leases": 10} {
					if a, ok := out[key].([]any); ok && len(a) > limit {
						out[key] = a[:limit]
						out[key+"_truncated"] = true
					}
				}
				entry["context"] = out
			}
			results[i] = entry
		}(i, g.peers[id])
	}
	wg.Wait()
	return node.Result{"gateway": true, "version": node.Version, "nodes": results, "resume": "Choose node_id explicitly for new work; preserve the returned rn1: work_id verbatim when resuming", "tools": len(transport.ToolNames)}, nil
}
func (g *Gateway) OpenWork(ctx context.Context, in node.OpenInput) (node.Result, error) {
	if in.WorkID != "" {
		p, local, err := g.route(in.WorkID)
		if err != nil {
			return nil, err
		}
		if in.NodeID != "" && in.NodeID != p.config.NodeID {
			return nil, fault("node_mismatch", "node_id contradicts routed work_id", false)
		}
		in.WorkID = local
		in.NodeID = p.config.NodeID
		return g.invoke(ctx, p, "workspace_open", in)
	}
	if in.NodeID == "" {
		return nil, fault("node_required", "creating work through a gateway requires an explicit node_id", false)
	}
	p := g.peers[in.NodeID]
	if p == nil {
		return nil, fault("node_not_registered", "unknown explicit node_id", false)
	}
	return g.invoke(ctx, p, "workspace_open", in)
}

// forward makes a detached JSON argument object; caller-owned inputs remain unchanged.
func (g *Gateway) forward(ctx context.Context, name, handle string, input any) (node.Result, error) {
	p, local, err := g.route(handle)
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	var args map[string]any
	if err = json.Unmarshal(b, &args); err != nil {
		return nil, err
	}
	args["work_id"] = local
	return g.invoke(ctx, p, name, args)
}
func (g *Gateway) Read(ctx context.Context, in node.ReadInput) (node.Result, error) {
	return g.forward(ctx, "read", in.WorkID, in)
}
func (g *Gateway) Search(ctx context.Context, in node.SearchInput) (node.Result, error) {
	return g.forward(ctx, "search", in.WorkID, in)
}
func (g *Gateway) Write(ctx context.Context, in node.WriteInput) (node.Result, error) {
	return g.forward(ctx, "write", in.WorkID, in)
}
func (g *Gateway) Edit(ctx context.Context, in node.EditInput) (node.Result, error) {
	return g.forward(ctx, "edit", in.WorkID, in)
}
func (g *Gateway) Exec(ctx context.Context, in node.ExecInput) (node.Result, error) {
	return g.forward(ctx, "exec", in.WorkID, in)
}
func (g *Gateway) ReadJob(ctx context.Context, in node.JobReadInput) (node.Result, error) {
	return g.forward(ctx, "job_read", in.WorkID, in)
}
func (g *Gateway) Input(ctx context.Context, in node.JobInput) (node.Result, error) {
	return g.forward(ctx, "job_input", in.WorkID, in)
}
func (g *Gateway) Cancel(ctx context.Context, in node.CancelInput) (node.Result, error) {
	return g.forward(ctx, "job_cancel", in.WorkID, in)
}
func (g *Gateway) Checkpoint(ctx context.Context, in node.CheckpointInput) (node.Result, error) {
	return g.forward(ctx, "checkpoint", in.WorkID, in)
}
func (g *Gateway) ComputerObserve(ctx context.Context, in node.ComputerObserveInput) (node.Result, error) {
	return g.forward(ctx, "computer_observe", in.WorkID, in)
}
func (g *Gateway) ComputerAct(ctx context.Context, in node.ComputerActInput) (node.Result, error) {
	return g.forward(ctx, "computer_act", in.WorkID, in)
}

var _ transport.Backend = (*Gateway)(nil)
