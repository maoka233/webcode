package security_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"webcode/internal/node"
	"webcode/internal/security"
	"webcode/internal/transport"
)

type tokenTransport struct {
	base       http.RoundTripper
	token      atomic.Value
	lastStatus atomic.Int32
}

func (t *tokenTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	copy := r.Clone(r.Context())
	copy.Header = r.Header.Clone()
	if raw, ok := t.token.Load().(string); ok && raw != "" {
		copy.Header.Set("Authorization", "Bearer "+raw)
	}
	res, err := t.base.RoundTrip(copy)
	if err == nil {
		t.lastStatus.Store(int32(res.StatusCode))
	}
	return res, err
}

// This is an isolated integration fixture, not a deployment or a new auth issuer.
// It proves that authenticated official-SDK calls reach the unchanged node, while
// rejected requests cannot discover or mutate work state. Existing ports are untouched.
func TestOAuthProtectedMCPOverTLS(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	issuer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/jwks" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: public, KeyID: "test-key", Algorithm: "EdDSA", Use: "sig"}}})
	}))
	defer issuer.Close()
	root := t.TempDir()
	n, err := node.Open(node.Config{StateDir: filepath.Join(root, "state"), NodeID: "auth-test", Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	mux := http.NewServeMux()
	server := httptest.NewUnstartedServer(mux)
	resourceURL := "https://" + server.Listener.Addr().String() + "/mcp"
	resource, err := security.NewResourceServer(security.OAuthConfig{Resource: resourceURL, Issuer: issuer.URL, JWKSURL: issuer.URL + "/jwks", Subject: "owner", Scopes: []string{"rn:control"}}, issuer.Client())
	if err != nil {
		t.Fatal(err)
	}
	mux.Handle("/mcp", resource.Protect(transport.Handler(n)))
	mux.Handle("/.well-known/oauth-protected-resource/mcp", resource.Metadata())
	server.StartTLS()
	defer server.Close()

	sign := func(subject, scope string, expiration time.Time) string {
		t.Helper()
		signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.EdDSA, Key: jose.JSONWebKey{Key: private, KeyID: "test-key"}}, (&jose.SignerOptions{}).WithType("at+jwt"))
		if err != nil {
			t.Fatal(err)
		}
		raw, err := jwt.Signed(signer).Claims(jwt.Claims{Issuer: issuer.URL, Subject: subject, Audience: jwt.Audience{resourceURL}, Expiry: jwt.NewNumericDate(expiration)}).Claims(map[string]any{"scope": scope}).Serialize()
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	baseClient := server.Client()
	// Public metadata must be discoverable without sending a bearer token.
	response, err := baseClient.Get(server.URL + "/.well-known/oauth-protected-resource/mcp")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil || response.StatusCode != 200 || !strings.Contains(string(body), resourceURL) {
		t.Fatal("resource discovery failed")
	}
	connect := func(t *testing.T) (*mcp.ClientSession, *tokenTransport) {
		t.Helper()
		round := &tokenTransport{base: baseClient.Transport}
		round.token.Store(sign("owner", "rn:control", time.Now().Add(time.Minute)))
		client := mcp.NewClient(&mcp.Implementation{Name: "auth-integration", Version: "1"}, nil)
		session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: resourceURL, HTTPClient: &http.Client{Transport: round}, DisableStandaloneSSE: true, MaxRetries: -1}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return session, round
	}
	session, _ := connect(t)
	defer session.Close()
	tools, err := session.ListTools(ctx, nil)
	if err != nil || len(tools.Tools) != 13 {
		t.Fatalf("authenticated tool discovery: %v", err)
	}
	call := func(name string, args any) *mcp.CallToolResult {
		t.Helper()
		r, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		if r.IsError {
			t.Fatalf("tool failed: %#v", r.StructuredContent)
		}
		return r
	}
	opened := call("workspace_open", map[string]any{"path": root, "goal": "isolated authenticated MCP acceptance", "operation_id": "auth-test-open"})
	data, _ := json.Marshal(opened.StructuredContent)
	var openedData struct {
		Work struct {
			ID string `json:"work_id"`
		} `json:"work"`
	}
	if json.Unmarshal(data, &openedData) != nil || openedData.Work.ID == "" {
		t.Fatal("no work handle")
	}
	work := openedData.Work.ID
	call("write", map[string]any{"work_id": work, "operation_id": "auth-test-write", "path": "proof.txt", "content": "authenticated\n"})
	read := call("read", map[string]any{"work_id": work, "path": "proof.txt"})
	data, _ = json.Marshal(read.StructuredContent)
	if !strings.Contains(string(data), "authenticated") {
		t.Fatal("authenticated file read failed")
	}

	for _, tc := range []struct {
		name, token string
		status      int32
	}{
		{"different_subject", sign("stranger", "rn:control", time.Now().Add(time.Minute)), 401},
		{"expired_after_connection", sign("owner", "rn:control", time.Now().Add(-time.Minute)), 401},
		{"insufficient_scope", sign("owner", "rn:read", time.Now().Add(time.Minute)), 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// An auth failure can close the SDK session. Use a fresh authenticated
			// connection for each assertion, not a previously closed connection.
			for _, kind := range []string{"list", "write"} {
				s, round := connect(t)
				round.token.Store(tc.token)
				var callErr error
				if kind == "list" {
					_, callErr = s.ListTools(ctx, nil)
				} else {
					_, callErr = s.CallTool(ctx, &mcp.CallToolParams{Name: "write", Arguments: map[string]any{"work_id": work, "operation_id": "must-not-write-" + tc.name, "path": "forbidden.txt", "content": "bad"}})
				}
				if callErr == nil || round.lastStatus.Load() != tc.status {
					t.Errorf("%s: actual HTTP status=%d want=%d, error=%v", kind, round.lastStatus.Load(), tc.status, callErr)
				}
				s.Close()
			}
		})
	}
	session.Close()
	session, _ = connect(t)
	defer session.Close()
	call("workspace_open", map[string]any{"work_id": work})
	call("read", map[string]any{"work_id": work, "path": "proof.txt"})
	var count int
	if err = n.DB.QueryRow("SELECT count(*) FROM operations WHERE id LIKE 'must-not-write-%'").Scan(&count); err != nil || count != 0 {
		t.Fatalf("unauthorized calls reached node: %d, %v", count, err)
	}
}
