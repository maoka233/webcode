package gateway_test

import (
	"context"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"webcode/internal/gateway"
	"webcode/internal/node"
	"webcode/internal/security"
	"webcode/internal/transport"
)

type httpsFixture struct {
	n                                         *node.Node
	root                                      string
	edge                                      *httptest.Server
	config                                    gateway.NodeConfig
	tokenFile, accessIDFile, accessSecretFile string
	accessRequired                            atomic.Bool
	edgeStatus                                atomic.Int32
}

func makeHTTPSNode(t *testing.T) *httpsFixture {
	t.Helper()
	root := t.TempDir()
	project := filepath.Join(root, "project")
	os.Mkdir(project, 0700)
	n, err := node.Open(node.Config{StateDir: filepath.Join(root, "state"), NodeID: "https-node", Root: root, Executable: testBinary})
	if err != nil {
		t.Fatal(err)
	}
	f := &httpsFixture{n: n, root: project}
	token := strings.Repeat("1", 64)
	credential, _ := security.NewNodeCredential(token)
	origin := httptest.NewServer(transport.HTTPHandler(n, transport.HTTPOptions{NodeID: n.NodeID, InstanceID: n.InstanceID, NodeCredential: credential}))
	u, _ := url.Parse(origin.URL)
	proxy := httputil.NewSingleHostReverseProxy(u)
	f.edge = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("end-user credential reached edge")
		}
		if code := f.edgeStatus.Load(); code != 0 {
			if code == 307 {
				w.Header().Set("Location", origin.URL+"/mcp")
			}
			w.WriteHeader(int(code))
			return
		}
		if f.accessRequired.Load() && (r.Header.Get("CF-Access-Client-Id") != "fixture.access" || r.Header.Get("CF-Access-Client-Secret") != "fixture_access_secret") {
			w.WriteHeader(403)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(func() { f.edge.Close(); origin.Close(); n.Close() })
	f.tokenFile = filepath.Join(root, "node.token")
	f.accessIDFile = filepath.Join(root, "access.id")
	f.accessSecretFile = filepath.Join(root, "access.secret")
	for file, value := range map[string]string{f.tokenFile: token, f.accessIDFile: "fixture.access", f.accessSecretFile: "fixture_access_secret"} {
		if err := os.WriteFile(file, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	caFile := filepath.Join(root, "edge-ca.pem")
	os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.edge.Certificate().Raw}), 0600)
	f.config = gateway.NodeConfig{NodeID: n.NodeID, InstanceID: n.InstanceID, Endpoint: f.edge.URL + "/mcp", HTTPSAuth: &gateway.HTTPSAuthConfig{TokenFile: f.tokenFile, CAFile: caFile}}
	return f
}
func TestHTTPSGatewayAcrossTLSProxyDevelopmentAndReconnect(t *testing.T) {
	unixOnly(t)
	f := makeHTTPSNode(t)
	f.accessRequired.Store(true)
	f.config.HTTPSAuth.Access = &gateway.CloudflareAccessConfig{ClientIDFile: f.accessIDFile, ClientSecretFile: f.accessSecretFile}
	makeGateway := func() (*gateway.Gateway, *httptest.Server) {
		g, err := gateway.New(gateway.Config{Nodes: []gateway.NodeConfig{f.config}})
		if err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(transport.HTTPHandler(g, transport.HTTPOptions{Gateway: true}))
		return g, server
	}
	g, h := makeGateway()
	defer g.Close()
	defer h.Close()
	s := connect(t, h.URL+"/mcp", nil)
	tools, err := s.ListTools(context.Background(), nil)
	if err != nil || len(tools.Tools) != len(transport.ToolNames) {
		t.Fatal("tool inventory", err)
	}
	work := call(t, s, "workspace_open", map[string]any{"node_id": f.n.NodeID, "path": f.root, "operation_id": "https-open", "goal": "TLS reverse proxy acceptance"})["work"].(map[string]any)["work_id"].(string)
	if !strings.HasPrefix(work, "rn1:"+f.n.NodeID+":"+f.n.InstanceID+":") {
		t.Fatal("lost pin")
	}
	call(t, s, "write", map[string]any{"work_id": work, "path": "answer.txt", "content": "41\n", "operation_id": "https-write"})
	read := call(t, s, "read", map[string]any{"work_id": work, "path": "answer.txt"})
	call(t, s, "edit", map[string]any{"work_id": work, "path": "answer.txt", "old": "41", "new": "42", "expected_sha256": read["sha256"], "operation_id": "https-edit"})
	args := map[string]any{"work_id": work, "operation_id": "https-exec-once", "command": "printf once >> executions.txt; sleep 1; test \"$(cat answer.txt)\" = 42; printf done", "wait_ms": 1}
	j := call(t, s, "exec", args)
	// Close the forwarding process connection while the independent node runner continues.
	s.Close()
	h.Close()
	g.Close()
	g2, h2 := makeGateway()
	defer g2.Close()
	defer h2.Close()
	s2 := connect(t, h2.URL+"/mcp", nil)
	r := await(t, s2, work, j["job_id"].(string))
	if r["exit_code"] != float64(0) {
		t.Fatal(r)
	}
	duplicate := call(t, s2, "exec", args)
	if duplicate["job_id"] != j["job_id"] {
		t.Fatal("retried operation spawned a new job")
	}
	b, err := os.ReadFile(filepath.Join(f.root, "executions.txt"))
	if err != nil || string(b) != "once" {
		t.Fatal("execution replay", string(b), err)
	}
	call(t, s2, "checkpoint", map[string]any{"work_id": work, "operation_id": "https-cp", "summary": "file/edit/exec verified through reverse proxy", "next_step": "done"})
	recovered := call(t, s2, "workspace_open", map[string]any{"work_id": work})
	if len(recovered["checkpoints"].([]any)) != 1 {
		t.Fatal("lost recovery")
	}
}
func TestHTTPSNodeAuthenticationTLSPinningAndEdgeErrors(t *testing.T) {
	f := makeHTTPSNode(t)
	cases := []struct {
		name   string
		change func(*gateway.NodeConfig)
		status int
		want   string
	}{
		{"wrong-node-secret", func(c *gateway.NodeConfig) {
			p := filepath.Join(t.TempDir(), "wrong")
			os.WriteFile(p, []byte(strings.Repeat("2", 64)), 0600)
			c.HTTPSAuth.TokenFile = p
		}, 0, "node_authentication_failed"},
		{"access-required", func(c *gateway.NodeConfig) { f.accessRequired.Store(true) }, 0, "node_authentication_failed"},
		{"untrusted-edge-certificate", func(c *gateway.NodeConfig) { c.HTTPSAuth.CAFile = "" }, 0, "node_transport_error"},
		{"stale-instance", func(c *gateway.NodeConfig) { c.InstanceID = "inst_" + strings.Repeat("0", 32) }, 0, "node_instance_mismatch"},
		{"redirect", func(c *gateway.NodeConfig) {}, 307, "node_redirect_rejected"},
		{"edge-unavailable", func(c *gateway.NodeConfig) {}, 530, "node_http_error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f.accessRequired.Store(false)
			f.edgeStatus.Store(int32(tc.status))
			c := f.config
			a := *c.HTTPSAuth
			c.HTTPSAuth = &a
			tc.change(&c)
			g, err := gateway.New(gateway.Config{Nodes: []gateway.NodeConfig{c}})
			if err != nil {
				t.Fatal(err)
			}
			defer g.Close()
			_, err = g.Context(context.Background(), node.ContextInput{NodeID: c.NodeID})
			if err == nil {
				t.Fatal("invalid peer accepted")
			}
			var fault *node.Fault
			if !errors.As(err, &fault) || fault.Code != tc.want {
				t.Fatalf("want %s got %v", tc.want, err)
			}
		})
	}
}
func TestHTTPSNodeRejectsConfigurationDowngrade(t *testing.T) {
	f := makeHTTPSNode(t)
	for name, change := range map[string]func(*gateway.NodeConfig){
		"mixed-auth":        func(c *gateway.NodeConfig) { c.TLS = &security.TLSClientConfig{} },
		"plaintext":         func(c *gateway.NodeConfig) { c.Endpoint = "http://127.0.0.1:1/mcp"; c.AllowLoopbackHTTP = true },
		"loopback-override": func(c *gateway.NodeConfig) { c.AllowLoopbackHTTP = true },
		"missing-token":     func(c *gateway.NodeConfig) { c.HTTPSAuth.TokenFile = "" },
		"partial-access": func(c *gateway.NodeConfig) {
			c.HTTPSAuth.Access = &gateway.CloudflareAccessConfig{ClientIDFile: f.accessIDFile}
		},
		"empty-query": func(c *gateway.NodeConfig) { c.Endpoint += "?" },
	} {
		t.Run(name, func(t *testing.T) {
			c := f.config
			a := *c.HTTPSAuth
			c.HTTPSAuth = &a
			change(&c)
			if g, err := gateway.New(gateway.Config{Nodes: []gateway.NodeConfig{c}}); err == nil {
				g.Close()
				t.Fatal("invalid node accepted")
			}
		})
	}
}
