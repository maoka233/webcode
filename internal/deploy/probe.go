package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"webcode/internal/transport"
)

type probeBearerTransport struct {
	base          http.RoundTripper
	origin, token string
}

func (t *probeBearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme+"://"+r.URL.Host != t.origin {
		return nil, errors.New("probe refused a credential-bearing request to another origin")
	}
	copy := r.Clone(r.Context())
	copy.Header = r.Header.Clone()
	copy.Header.Set("Authorization", "Bearer "+t.token)
	return t.base.RoundTrip(copy)
}

// A successful HTTP exchange is not necessarily a successful MCP operation.
// Require real protocol negotiation, the complete tool contract and a read-only
// context result. Never return remote bodies or bearer credentials in errors.
func probeEndpoints(ctx context.Context, client *http.Client, publicURL, issuerURL, nodeID, token string) error {
	check := func(method, raw, body string, want int, validate func(map[string]any) bool) error {
		req, err := http.NewRequestWithContext(ctx, method, raw, strings.NewReader(body))
		if err != nil {
			return errors.New("invalid probe endpoint")
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		res, err := client.Do(req)
		if err != nil {
			return errors.New("public endpoint request failed")
		}
		defer res.Body.Close()
		if res.StatusCode != want {
			return fmt.Errorf("public endpoint %s returned HTTP %d, expected %d", req.URL.Path, res.StatusCode, want)
		}
		if validate != nil {
			var data map[string]any
			if json.NewDecoder(io.LimitReader(res.Body, 65536)).Decode(&data) != nil || !validate(data) {
				return errors.New("public endpoint response did not match expected identity")
			}
		}
		return nil
	}
	if err := check("GET", publicURL+"/healthz", "", 200, func(v map[string]any) bool { return v["status"] == "ok" && v["node_id"] == nodeID }); err != nil {
		return err
	}
	// The embedded issuer must not hand an anonymous caller owner credentials.
	if err := check("POST", issuerURL+"/token", "{}", 404, nil); err != nil {
		return fmt.Errorf("public signing endpoint is not closed: %w", err)
	}
	if err := check("POST", publicURL+"/mcp", "{}", 401, nil); err != nil {
		return err
	}
	if err := check("GET", publicURL+"/.well-known/oauth-protected-resource/mcp", "", 200, func(v map[string]any) bool {
		if v["resource"] != publicURL+"/mcp" {
			return false
		}
		a, ok := v["authorization_servers"].([]any)
		return ok && len(a) == 1 && a[0] == issuerURL
	}); err != nil {
		return err
	}
	u, err := url.Parse(publicURL)
	if err != nil {
		return errors.New("invalid public URL")
	}
	base := client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	authClient := *client
	authClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	authClient.Transport = &probeBearerTransport{base: base, origin: u.Scheme + "://" + u.Host, token: token}
	sdk := mcp.NewClient(&mcp.Implementation{Name: "webcode-public-probe", Version: "1"}, nil)
	session, err := sdk.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: publicURL + "/mcp", HTTPClient: &authClient, DisableStandaloneSSE: true, MaxRetries: -1}, nil)
	if err != nil {
		return errors.New("authenticated MCP connection or protocol negotiation failed")
	}
	defer session.Close()
	result, err := session.ListTools(ctx, nil)
	if err != nil {
		return errors.New("authenticated MCP tools/list failed")
	}
	names := make([]string, 0, len(result.Tools))
	for _, tool := range result.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	want := append([]string{}, transport.ToolNames...)
	slices.Sort(want)
	if !slices.Equal(names, want) {
		return errors.New("authenticated MCP tool catalogue does not match webcode")
	}
	called, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "context", Arguments: map[string]any{"node_id": nodeID}})
	if err != nil || called.IsError {
		return errors.New("authenticated MCP context tool failed")
	}
	data, err := json.Marshal(called.StructuredContent)
	if err != nil {
		return errors.New("MCP context has invalid structured content")
	}
	var current struct {
		NodeID     string `json:"node_id"`
		InstanceID string `json:"instance_id"`
		Version    string `json:"version"`
	}
	if json.Unmarshal(data, &current) != nil || current.NodeID != nodeID || current.InstanceID == "" || current.Version == "" {
		return errors.New("authenticated MCP context identity mismatch")
	}
	return nil
}
