package gateway_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"webcode/internal/gateway"
	"webcode/internal/security"
	"webcode/internal/transport"
)

// Use a fresh gateway process for each case: ProxyFromEnvironment caches the
// environment, and a successful direct connection to node.invalid must not
// depend on either external DNS or a proxy.
func TestGatewayLoopbackEndpointProcess(t *testing.T) {
	unixOnly(t)
	for _, scenario := range []struct {
		name string
		want string
	}{
		{"authenticated-receipt", ""},
		{"wrong-token", "node_authentication_failed"},
		{"stale-instance", "node_instance_mismatch"},
		{"wrong-response-instance", "node_instance_mismatch"},
		{"redirect", "node_redirect_rejected"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			f := makeNode(t, "loopback-node", nil)
			f.http.Close()
			token := strings.Repeat("1", 64)
			sentToken := token
			if scenario.name == "wrong-token" {
				sentToken = strings.Repeat("2", 64)
			}
			tokenFile := filepath.Join(t.TempDir(), "node.token")
			if err := os.WriteFile(tokenFile, []byte(sentToken), 0600); err != nil {
				t.Fatal(err)
			}
			credential, err := security.NewNodeCredential(token)
			if err != nil {
				t.Fatal(err)
			}
			instance := f.n.InstanceID
			if scenario.name == "stale-instance" {
				instance = "inst_" + strings.Repeat("0", 32)
			}

			var proxyRequests, originRequests atomic.Int32
			var badHost, leakedHeader, badIdentity, badCredential atomic.Bool
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				proxyRequests.Add(1)
				http.Error(w, "unexpected proxy or redirect", http.StatusBadGateway)
			}))
			t.Cleanup(proxy.Close)
			for _, name := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy"} {
				t.Setenv(name, proxy.URL)
			}
			for _, name := range []string{"NO_PROXY", "no_proxy", "REQUEST_METHOD"} {
				t.Setenv(name, "")
			}

			handler := transport.HTTPHandler(f.n, transport.HTTPOptions{
				NodeID: f.n.NodeID, InstanceID: f.n.InstanceID,
				NodeCredential: credential, AllowedHost: "node.invalid",
			})
			f.http = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				originRequests.Add(1)
				if r.Host != "node.invalid" || r.URL.Path != "/mcp" {
					badHost.Store(true)
				}
				for _, name := range []string{"Authorization", "Cookie", "Proxy-Authorization", "CF-Access-Client-Id", "CF-Access-Client-Secret", "Cf-Access-Jwt-Assertion"} {
					if r.Header.Get(name) != "" {
						leakedHeader.Store(true)
					}
				}
				if r.Header.Get(transport.NodeHeader) != f.n.NodeID || r.Header.Get(transport.InstanceHeader) != instance {
					badIdentity.Store(true)
				}
				if r.Header.Get(security.NodeCredentialHeader) != sentToken {
					badCredential.Store(true)
				}
				if scenario.name == "redirect" {
					w.Header().Set("Location", proxy.URL+"/mcp")
					w.WriteHeader(http.StatusTemporaryRedirect)
					return
				}
				if scenario.name == "wrong-response-instance" {
					// The real authenticated handler receives the request, but
					// a peer with a stale response identity must still fail.
					recorded := httptest.NewRecorder()
					handler.ServeHTTP(recorded, r)
					for name, values := range recorded.Header() {
						w.Header()[name] = append([]string(nil), values...)
					}
					w.Header().Set(transport.InstanceHeader, "inst_"+strings.Repeat("0", 32))
					w.WriteHeader(recorded.Code)
					_, _ = io.Copy(w, recorded.Body)
					return
				}
				handler.ServeHTTP(w, r)
			}))
			config := gateway.NodeConfig{
				NodeID: f.n.NodeID, InstanceID: instance,
				Endpoint:         "https://node.invalid/mcp",
				LoopbackEndpoint: f.http.URL + "/mcp",
				HTTPSAuth:        &gateway.HTTPSAuthConfig{TokenFile: tokenFile},
			}
			address := freeAddress(t)
			endpoint := "http://" + address
			cfg := configFile(t, t.TempDir(), map[string]any{
				"gateway": gateway.Config{Nodes: []gateway.NodeConfig{config}, RequestTimeoutMS: 2000},
			})
			args := []string{"gateway", "--config", cfg, "--listen", address}
			direct := &http.Transport{Proxy: nil}
			t.Cleanup(direct.CloseIdleConnections)
			client := &http.Client{Transport: loopbackClientHeaders{base: direct}, Timeout: 5 * time.Second}
			process := startProcess(t, args, endpoint, client)
			session := connect(t, endpoint+"/mcp", client)
			if scenario.want != "" {
				wantFault(t, session, "context", map[string]any{"node_id": config.NodeID}, scenario.want)
			} else {
				result := call(t, session, "context", map[string]any{"node_id": config.NodeID})
				if result["node_id"] != config.NodeID || result["instance_id"] != config.InstanceID {
					t.Fatalf("node identity changed: %#v", result)
				}
				work := openWork(t, session, f, "loopback-open")
				execution := map[string]any{
					"work_id": work, "operation_id": "loopback-exec",
					"command": "printf loopback-receipt", "wait_ms": 1,
				}
				job := call(t, session, "exec", execution)
				id := job["job_id"].(string)
				if done := await(t, session, work, id); done["exit_code"] != float64(0) {
					t.Fatalf("node job failed: %#v", done)
				}
				// The durable node receipt survives replacement of the
				// forwarding process; replay must not start a second job.
				session.Close()
				if err := process.Process.Kill(); err != nil {
					t.Fatal(err)
				}
				_ = process.Wait()
				startProcess(t, args, endpoint, client)
				session = connect(t, endpoint+"/mcp", client)
				replay := call(t, session, "exec", execution)
				if replay["job_id"] != id {
					t.Fatal("replayed operation created a different node job")
				}
				log := call(t, session, "job_read", map[string]any{"work_id": work, "job_id": id, "cursor": 0})
				if log["output"] != "loopback-receipt" || log["exit_code"] != float64(0) {
					t.Fatalf("durable receipt was not preserved: %#v", log)
				}
			}
			if originRequests.Load() == 0 {
				t.Fatal("loopback origin was never contacted")
			}
			if badHost.Load() || leakedHeader.Load() || badIdentity.Load() || badCredential.Load() {
				t.Fatalf("origin boundary violated: host=%v client_headers=%v identity=%v credential=%v",
					badHost.Load(), leakedHeader.Load(), badIdentity.Load(), badCredential.Load())
			}
			if got := proxyRequests.Load(); got != 0 {
				t.Fatalf("loopback request used an environment proxy or followed a redirect: %d requests", got)
			}
		})
	}
}

type loopbackClientHeaders struct{ base http.RoundTripper }

func (h loopbackClientHeaders) RoundTrip(r *http.Request) (*http.Response, error) {
	out := r.Clone(r.Context())
	out.Header = r.Header.Clone()
	out.Header.Set("Authorization", "Bearer fixture-user-token")
	out.Header.Set("Cookie", "fixture_session=user-cookie")
	out.Header.Set("Proxy-Authorization", "Basic fixture-user-proxy")
	return h.base.RoundTrip(out)
}

func TestGatewayLoopbackEndpointRejectsUnsafeConfiguration(t *testing.T) {
	pki := makePKI(t)
	tokenFile := filepath.Join(t.TempDir(), "node.token")
	if err := os.WriteFile(tokenFile, []byte(strings.Repeat("1", 64)), 0600); err != nil {
		t.Fatal(err)
	}
	good := gateway.NodeConfig{
		NodeID: "loopback-node", InstanceID: "inst_" + strings.Repeat("1", 32),
		Endpoint:         "https://node.invalid/mcp",
		LoopbackEndpoint: "http://127.0.0.1:12345/mcp",
		HTTPSAuth:        &gateway.HTTPSAuthConfig{TokenFile: tokenFile},
	}
	for _, tc := range []struct {
		name   string
		change func(*gateway.NodeConfig)
	}{
		{"hostname", func(c *gateway.NodeConfig) { c.LoopbackEndpoint = "http://localhost:12345/mcp" }},
		{"remote-address", func(c *gateway.NodeConfig) { c.LoopbackEndpoint = "http://192.0.2.1:12345/mcp" }},
		{"wildcard-address", func(c *gateway.NodeConfig) { c.LoopbackEndpoint = "http://0.0.0.0:12345/mcp" }},
		{"https-local", func(c *gateway.NodeConfig) { c.LoopbackEndpoint = "https://127.0.0.1:12345/mcp" }},
		{"missing-port", func(c *gateway.NodeConfig) { c.LoopbackEndpoint = "http://127.0.0.1/mcp" }},
		{"zero-port", func(c *gateway.NodeConfig) { c.LoopbackEndpoint = "http://127.0.0.1:0/mcp" }},
		{"wrong-path", func(c *gateway.NodeConfig) { c.LoopbackEndpoint = "http://127.0.0.1:12345/other" }},
		{"userinfo", func(c *gateway.NodeConfig) { c.LoopbackEndpoint = "http://user:pass@127.0.0.1:12345/mcp" }},
		{"query", func(c *gateway.NodeConfig) { c.LoopbackEndpoint += "?route=x" }},
		{"empty-query", func(c *gateway.NodeConfig) { c.LoopbackEndpoint += "?" }},
		{"fragment", func(c *gateway.NodeConfig) { c.LoopbackEndpoint += "#route" }},
		{"plaintext-canonical", func(c *gateway.NodeConfig) { c.Endpoint = "http://127.0.0.1:12345/mcp" }},
		{"missing-https-auth", func(c *gateway.NodeConfig) { c.HTTPSAuth = nil }},
		{"missing-token", func(c *gateway.NodeConfig) { c.HTTPSAuth.TokenFile = "" }},
		{"mtls", func(c *gateway.NodeConfig) { c.TLS = &security.TLSClientConfig{} }},
		{"mtls-only", func(c *gateway.NodeConfig) {
			c.HTTPSAuth = nil
			c.TLS = &security.TLSClientConfig{
				CAFile: pki.caFile, CertFile: pki.clientCert, KeyFile: pki.clientKey,
				ServerName: "node.invalid", ServerURI: "spiffe://rn-next/node/loopback-node",
			}
		}},
		{"custom-ca", func(c *gateway.NodeConfig) { c.HTTPSAuth.CAFile = pki.caFile }},
		{"cloudflare-access", func(c *gateway.NodeConfig) {
			c.HTTPSAuth.Access = &gateway.CloudflareAccessConfig{ClientIDFile: tokenFile, ClientSecretFile: tokenFile}
		}},
		{"development-http", func(c *gateway.NodeConfig) { c.AllowLoopbackHTTP = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := good
			auth := *good.HTTPSAuth
			config.HTTPSAuth = &auth
			tc.change(&config)
			if g, err := gateway.New(gateway.Config{Nodes: []gateway.NodeConfig{config}}); err == nil {
				g.Close()
				t.Fatal("unsafe or ambiguous loopback configuration was accepted")
			}
		})
	}
}
