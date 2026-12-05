package deploy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"webcode/internal/node"
	"webcode/internal/transport"
)

func TestProbeRequiresRealMCPResults(t *testing.T) {
	for _, mode := range []string{"healthy", "issuer_open", "health_502", "auth_502", "auth_500", "auth_404", "auth_bad_json", "auth_rpc_error", "wrong_metadata", "wrong_context"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			n, err := node.Open(node.Config{StateDir: filepath.Join(root, "state"), NodeID: "probe-node", Root: root})
			if err != nil {
				t.Fatal(err)
			}
			defer n.Close()
			core := transport.HTTPHandler(n, transport.HTTPOptions{NodeID: n.NodeID, InstanceID: n.InstanceID})
			var address string
			authRequests := 0
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/healthz":
					if mode == "health_502" {
						w.WriteHeader(502)
						return
					}
					fmt.Fprint(w, `{"status":"ok","node_id":"probe-node"}`)
				case "/token":
					if mode == "issuer_open" {
						fmt.Fprint(w, `{"access_token":"not-actually-secret"}`)
						return
					}
					http.NotFound(w, r)
				case "/.well-known/oauth-protected-resource/mcp":
					audience := address + "/mcp"
					if mode == "wrong_metadata" {
						audience = "https://wrong.example.test/mcp"
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"resource": audience, "authorization_servers": []string{address}})
				case "/mcp":
					if r.Header.Get("Authorization") != "Bearer fixture-owner-token" {
						w.WriteHeader(401)
						return
					}
					authRequests++
					switch mode {
					case "auth_502":
						w.WriteHeader(502)
						return
					case "auth_500":
						w.WriteHeader(500)
						return
					case "auth_404":
						w.WriteHeader(404)
						return
					case "auth_bad_json":
						fmt.Fprint(w, `not MCP JSON`)
						return
					case "auth_rpc_error":
						fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"error":{"code":-32603,"message":"failed"}}`)
						return
					}
					core.ServeHTTP(w, r)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			address = server.URL
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			id := "probe-node"
			if mode == "wrong_context" {
				id = "other-node"
			}
			err = probeEndpoints(ctx, server.Client(), address, address, id, "fixture-owner-token")
			if (err == nil) != (mode == "healthy") {
				t.Fatalf("mode=%s error=%v", mode, err)
			}
			if err != nil && strings.Contains(err.Error(), "fixture-owner-token") {
				t.Fatal("probe exposed credentials")
			}
			if mode == "healthy" && authRequests < 3 {
				t.Fatal("probe skipped protocol/tool operations")
			}
		})
	}
}
