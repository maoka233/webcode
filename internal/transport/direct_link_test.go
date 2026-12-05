package transport

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"webcode/internal/security"
)

type directLogBuffer struct {
	mu   sync.Mutex
	text strings.Builder
}

func (b *directLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.Write(p)
}
func (b *directLogBuffer) String() string { b.mu.Lock(); defer b.mu.Unlock(); return b.text.String() }

func TestDirectLinkRealMCPLoopAndOriginalOAuth(t *testing.T) {
	unixOnly(t)
	f := setup(t)
	token := strings.Repeat("d5", 32)
	path := "/direct/" + token + "/mcp"
	d, err := security.NewDirectLink(token)
	if err != nil {
		t.Fatal(err)
	}
	oauth, err := security.NewResourceServer(security.OAuthConfig{Resource: "https://wb.test/mcp", Issuer: "https://issuer.invalid", JWKSURL: "https://issuer.invalid/jwks", Subject: "owner", Scopes: []string{"rn:control"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	logs := &directLogBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(logs, nil)))
	defer slog.SetDefault(previous)
	h := HTTPHandler(f.n, HTTPOptions{NodeID: f.n.NodeID, InstanceID: f.n.InstanceID, OAuth: oauth, DirectLink: d})
	server := httptest.NewServer(h)
	defer server.Close()
	direct := connect(t, server.URL+path)
	defer direct.Close()
	tools, err := direct.ListTools(context.Background(), nil)
	if err != nil || len(tools.Tools) != 13 {
		t.Fatalf("direct tools: %v", err)
	}
	opened := call(t, direct, "workspace_open", map[string]any{"path": f.root, "goal": "direct fixture", "operation_id": "direct-open"})
	w := opened["work"].(map[string]any)["work_id"].(string)
	call(t, direct, "write", map[string]any{"work_id": w, "operation_id": "direct-write", "path": "direct-proof.txt", "content": "one"})
	file := call(t, direct, "read", map[string]any{"work_id": w, "path": "direct-proof.txt"})
	call(t, direct, "edit", map[string]any{"work_id": w, "operation_id": "direct-edit", "path": "direct-proof.txt", "expected_sha256": file["sha256"], "old": "one", "new": "two"})
	args := map[string]any{"work_id": w, "operation_id": "direct-exec", "command": "test \"$(cat direct-proof.txt)\" = two; printf DIRECT_OK", "wait_ms": 5000}
	job := call(t, direct, "exec", args)
	if job["successful"] != true || job["output"] != "DIRECT_OK" {
		t.Fatal("direct execution failed")
	}
	if call(t, direct, "exec", args)["job_id"] != job["job_id"] {
		t.Fatal("direct retry duplicated job")
	}
	// Both endpoints use the same node and operation store.
	original := call(t, f.session, "context", map[string]any{"query": "operation:direct-exec"})
	if original["selected_operation"].(map[string]any)["job_id"] != job["job_id"] {
		t.Fatal("different task stores")
	}
	response, err := http.Post(server.URL+"/mcp", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, response.Body)
	response.Body.Close()
	if response.StatusCode != 401 || response.Header.Get("WWW-Authenticate") == "" {
		t.Fatal("original OAuth no longer enforced")
	}
	for _, p := range []string{"/direct/" + strings.Repeat("e6", 32) + "/mcp", "//direct/" + token + "/mcp", path + "/", path + "?secret=" + token, "/other/" + token} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("POST", server.URL+p, strings.NewReader(`{}`)))
		if rec.Code != 404 || rec.Header().Get("Location") != "" || rec.Header().Get("WWW-Authenticate") != "" {
			t.Fatal("invalid link reached MCP or redirected")
		}
	}
	if strings.Contains(logs.String(), token) {
		t.Fatal("URL credential appeared in application logs")
	}
}

func TestDirectLinkHostAndCrossOriginStillEnforced(t *testing.T) {
	f := setup(t)
	token := strings.Repeat("f7", 32)
	d, err := security.NewDirectLink(token)
	if err != nil {
		t.Fatal(err)
	}
	h := HTTPHandler(f.n, HTTPOptions{AllowedHost: "wb.test", DirectLink: d})
	for _, tc := range []struct{ host, origin string }{{"wrong.test", ""}, {"wb.test", "https://wrong.test"}} {
		r := httptest.NewRequest("POST", "https://"+tc.host+"/direct/"+token+"/mcp", strings.NewReader(`{}`))
		if tc.origin != "" {
			r.Header.Set("Origin", tc.origin)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != 403 {
			t.Fatal("host/origin check was bypassed")
		}
	}
}
