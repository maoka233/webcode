package gateway_test

import (
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"webcode/internal/gateway"
	"webcode/internal/security"
	"webcode/internal/transport"
)

// Every scenario starts the real gateway in a fresh process. Go caches
// ProxyFromEnvironment on first use, so changing the test process environment
// alone would not isolate proxy and NO_PROXY behavior.
func TestGatewayHTTPSProxyProcess(t *testing.T) {
	for _, scenario := range []string{
		"connect", "no-proxy-domain", "loopback",
		"untrusted-certificate", "wrong-hostname", "wrong-node-secret",
		"stale-instance", "mutual-tls",
	} {
		t.Run(scenario, func(t *testing.T) {
			// localhost. resolves locally if NO_PROXY applies, but unlike the
			// literal localhost/loopback special case it exercises CONNECT.
			host := "localhost."
			if scenario == "loopback" {
				host = "127.0.0.1"
			}
			config, target := proxyNodeFixture(t, host, scenario == "mutual-tls")
			_, port, err := net.SplitHostPort(target)
			if err != nil {
				t.Fatal(err)
			}
			noProxy, wantFaultCode := "", ""
			wantConnect := true
			switch scenario {
			case "no-proxy-domain":
				noProxy, wantConnect = host, false
			case "loopback":
				host, wantConnect = "127.0.0.1", false
			case "untrusted-certificate":
				config.HTTPSAuth.CAFile = ""
				wantFaultCode = "node_transport_error"
			case "wrong-hostname":
				host, wantFaultCode = "untrusted.invalid", "node_transport_error"
			case "wrong-node-secret":
				tokenFile := filepath.Join(t.TempDir(), "wrong.token")
				if err := os.WriteFile(tokenFile, []byte(strings.Repeat("2", 64)), 0600); err != nil {
					t.Fatal(err)
				}
				config.HTTPSAuth.TokenFile = tokenFile
				wantFaultCode = "node_authentication_failed"
			case "stale-instance":
				config.InstanceID = "inst_" + strings.Repeat("0", 32)
				wantFaultCode = "node_instance_mismatch"
			}
			authority := net.JoinHostPort(host, port)
			config.Endpoint = "https://" + authority + "/mcp"
			proxy, connects := connectProxyFixture(t, authority, target)
			proxyURL, err := url.Parse(proxy.URL)
			if err != nil {
				t.Fatal(err)
			}
			proxyURL.User = url.UserPassword("fixture-proxy", "fixture-proxy-secret")
			for _, name := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy"} {
				t.Setenv(name, proxyURL.String())
			}
			for _, name := range []string{"NO_PROXY", "no_proxy"} {
				t.Setenv(name, noProxy)
			}
			for _, name := range []string{"ALL_PROXY", "all_proxy", "REQUEST_METHOD"} {
				t.Setenv(name, "")
			}

			address := freeAddress(t)
			endpoint := "http://" + address
			cfg := configFile(t, t.TempDir(), map[string]any{
				"gateway": gateway.Config{Nodes: []gateway.NodeConfig{config}},
			})
			startProcess(t, []string{"gateway", "--config", cfg, "--listen", address}, endpoint, nil)
			session := connect(t, endpoint+"/mcp", nil)
			args := map[string]any{"node_id": config.NodeID}
			if wantFaultCode != "" {
				wantFault(t, session, "context", args, wantFaultCode)
			} else {
				result := call(t, session, "context", args)
				if result["node_id"] != config.NodeID || result["instance_id"] != config.InstanceID {
					t.Fatalf("node identity was not preserved: %#v", result)
				}
			}
			if got := connects.Load(); (got > 0) != wantConnect {
				t.Fatalf("CONNECT count=%d, want proxy=%v", got, wantConnect)
			}
		})
	}
}

func proxyNodeFixture(t *testing.T, host string, mutualTLS bool) (gateway.NodeConfig, string) {
	t.Helper()
	pki := makePKI(t)
	f := makeNode(t, "proxy-node", nil)
	certFile, keyFile := pki.issue(t, "proxy-edge", "spiffe://rn-next/node/proxy-node", true)
	edge := httptest.NewUnstartedServer(nil)
	target := edge.Listener.Addr().String()
	_, port, err := net.SplitHostPort(target)
	if err != nil {
		t.Fatal(err)
	}
	options := transport.HTTPOptions{
		NodeID: f.n.NodeID, InstanceID: f.n.InstanceID,
		AllowedHost: net.JoinHostPort(host, port),
	}
	config := gateway.NodeConfig{NodeID: f.n.NodeID, InstanceID: f.n.InstanceID}
	if mutualTLS {
		edge.TLS, err = security.ServerTLS(certFile, keyFile, pki.caFile, "spiffe://rn-next/gateway/main")
		if err != nil {
			t.Fatal(err)
		}
		config.TLS = &security.TLSClientConfig{
			CAFile: pki.caFile, CertFile: pki.clientCert, KeyFile: pki.clientKey,
			ServerName: "localhost", ServerURI: "spiffe://rn-next/node/proxy-node",
		}
	} else {
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			t.Fatal(err)
		}
		edge.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
		tokenFile := filepath.Join(t.TempDir(), "node.token")
		token := strings.Repeat("1", 64)
		if err := os.WriteFile(tokenFile, []byte(token), 0600); err != nil {
			t.Fatal(err)
		}
		options.NodeCredential, err = security.NewNodeCredential(token)
		if err != nil {
			t.Fatal(err)
		}
		config.HTTPSAuth = &gateway.HTTPSAuthConfig{TokenFile: tokenFile, CAFile: pki.caFile}
	}
	handler := transport.HTTPHandler(f.n, options)
	edge.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, key := range []string{"Proxy-Authorization", "Authorization", "Cookie"} {
			if r.Header.Get(key) != "" {
				t.Errorf("proxy or browser credential reached node header %s", key)
			}
		}
		handler.ServeHTTP(w, r)
	})
	edge.StartTLS()
	t.Cleanup(edge.Close)
	return config, target
}

// The proxy only permits the fixture authority, and only dials its loopback
// TLS listener. Tests never need an external DNS answer or remote service.
func connectProxyFixture(t *testing.T, authority, target string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var connects atomic.Int32
	var mu sync.Mutex
	var connections []net.Conn
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != authority {
			t.Errorf("unexpected proxy request: %s %s", r.Method, r.Host)
			http.Error(w, "unexpected proxy target", http.StatusBadGateway)
			return
		}
		for _, key := range []string{"Authorization", "Cookie", security.NodeCredentialHeader, "CF-Access-Client-Id", "CF-Access-Client-Secret"} {
			if r.Header.Get(key) != "" {
				t.Errorf("node or browser credential reached CONNECT header %s", key)
			}
		}
		wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("fixture-proxy:fixture-proxy-secret"))
		if r.Header.Get("Proxy-Authorization") != wantAuth {
			t.Error("proxy authentication was not supplied to CONNECT")
			http.Error(w, "proxy authentication required", http.StatusProxyAuthRequired)
			return
		}
		upstream, err := net.DialTimeout("tcp", target, time.Second)
		if err != nil {
			t.Error(err)
			http.Error(w, "fixture unavailable", http.StatusBadGateway)
			return
		}
		client, buffered, err := w.(http.Hijacker).Hijack()
		if err != nil {
			upstream.Close()
			t.Error(err)
			return
		}
		mu.Lock()
		connections = append(connections, client, upstream)
		mu.Unlock()
		defer client.Close()
		defer upstream.Close()
		if _, err = fmt.Fprint(buffered, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			t.Error(err)
			return
		}
		if err = buffered.Flush(); err != nil {
			t.Error(err)
			return
		}
		connects.Add(1)
		done := make(chan struct{})
		go func() {
			_, _ = io.Copy(upstream, buffered)
			upstream.Close()
			close(done)
		}()
		_, _ = io.Copy(client, upstream)
		client.Close()
		upstream.Close()
		<-done
	}))
	t.Cleanup(func() {
		mu.Lock()
		for _, conn := range connections {
			conn.Close()
		}
		mu.Unlock()
		proxy.Close()
	})
	return proxy, &connects
}
