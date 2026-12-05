package gateway_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"webcode/internal/gateway"
	"webcode/internal/node"
)

func freeAddress(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := l.Addr().String()
	l.Close()
	return address
}
func configFile(t *testing.T, root string, config any) string {
	t.Helper()
	b, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "config.json")
	if err = os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}
func startProcess(t *testing.T, args []string, endpoint string, client *http.Client) *exec.Cmd {
	t.Helper()
	if client == nil {
		client = &http.Client{Timeout: time.Second}
	}
	logPath := filepath.Join(t.TempDir(), "process.log")
	log, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(testBinary, args...)
	cmd.Stdout = log
	cmd.Stderr = log
	if err = cmd.Start(); err != nil {
		log.Close()
		t.Fatal(err)
	}
	log.Close()
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	})
	deadline := time.Now().Add(8 * time.Second)
	for {
		res, err := client.Get(endpoint + "/healthz")
		if err == nil {
			var status map[string]any
			json.NewDecoder(res.Body).Decode(&status)
			res.Body.Close()
			if res.StatusCode == 200 && status["version"] == node.Version {
				return cmd
			}
		}
		if time.Now().After(deadline) {
			data, _ := os.ReadFile(logPath)
			t.Fatalf("process startup failed: %s", data)
		}
		time.Sleep(25 * time.Millisecond)
	}
}
func TestGatewayProcessRestartKeepsNodeJobAndCursor(t *testing.T) {
	unixOnly(t)
	a := makeNode(t, "alpha", nil)
	address := freeAddress(t)
	endpoint := "http://" + address
	cfg := configFile(t, t.TempDir(), map[string]any{"gateway": gateway.Config{Nodes: []gateway.NodeConfig{a.config}}})
	args := []string{"gateway", "--config", cfg, "--listen", address}
	first := startProcess(t, args, endpoint, nil)
	s := connect(t, endpoint+"/mcp", nil)
	w := openWork(t, s, a, "restart-open")
	execution := map[string]any{"work_id": w, "operation_id": "restart-job", "command": "printf 'before\\n'; sleep 2; printf 'after\\n'; printf 1 >> marker", "wait_ms": 500}
	job := call(t, s, "exec", execution)
	id := job["job_id"].(string)
	cursor := job["next_cursor"]
	if job["output"] != "before\n" {
		t.Fatalf("job not running %#v", job)
	}
	if err := first.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	first.Wait()
	s.Close()
	startProcess(t, args, endpoint, nil)
	s = connect(t, endpoint+"/mcp", nil)
	resume := call(t, s, "workspace_open", map[string]any{"work_id": w})
	if resume["work"].(map[string]any)["work_id"] != w {
		t.Fatal("work changed")
	}
	if done := await(t, s, w, id); done["exit_code"] != float64(0) {
		t.Fatal(done)
	}
	log := call(t, s, "job_read", map[string]any{"work_id": w, "job_id": id, "cursor": cursor})
	if log["output"] != "after\n" {
		t.Fatalf("log replayed or lost %#v", log)
	}
	execution["wait_ms"] = 0
	retry := call(t, s, "exec", execution)
	if retry["job_id"] != id {
		t.Fatal("gateway retry duplicated job")
	}
	marker, err := os.ReadFile(filepath.Join(a.root, "marker"))
	if err != nil || string(marker) != "1" {
		t.Fatal("duplicate side effect", err)
	}
}
func TestGatewayLostResponseReusesOperation(t *testing.T) {
	unixOnly(t)
	a := makeNode(t, "alpha", nil)
	_, h, s := newGateway(t, a)
	w := openWork(t, s, a, "open")
	input := map[string]any{"work_id": w, "operation_id": "lost-response", "command": "sleep 0.5; printf once >> marker", "wait_ms": 5000}
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Millisecond)
	_, _ = s.CallTool(ctx, &mcp.CallToolParams{Name: "exec", Arguments: input})
	cancel()
	s.Close()
	s = connect(t, h.URL+"/mcp", nil)
	input["wait_ms"] = 0
	j := call(t, s, "exec", input)
	if r := await(t, s, w, j["job_id"].(string)); r["exit_code"] != float64(0) {
		t.Fatal(r)
	}
	data, err := os.ReadFile(filepath.Join(a.root, "marker"))
	if err != nil || string(data) != "once" {
		t.Fatal("duplicate after lost response", err)
	}
	var count int
	if err = a.n.DB.QueryRow("SELECT count(*) FROM jobs").Scan(&count); err != nil || count != 1 {
		t.Fatal("wrong job count", count, err)
	}
}
func TestGatewayStandardStdio(t *testing.T) {
	a := makeNode(t, "alpha", nil)
	config := configFile(t, t.TempDir(), map[string]any{"gateway": gateway.Config{Nodes: []gateway.NodeConfig{a.config}}})
	client := mcp.NewClient(&mcp.Implementation{Name: "gateway-stdio-test", Version: "1"}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s, err := client.Connect(ctx, &mcp.CommandTransport{Command: exec.Command(testBinary, "gateway", "--config", config, "--stdio")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	tools, err := s.ListTools(ctx, nil)
	if err != nil || len(tools.Tools) != 13 {
		t.Fatal(err)
	}
	openWork(t, s, a, "stdio-open")
}
func TestServeCLIWithOAuthAndTLS(t *testing.T) {
	unixOnly(t)
	pki := makePKI(t)
	root := t.TempDir()
	address := freeAddress(t)
	base := "https://" + address
	cert, keyFile := pki.issue(t, "oauth-node", "spiffe://rn-next/node/cli", true)
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	issuer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: pub, KeyID: "cli-key", Algorithm: "EdDSA", Use: "sig"}}})
	}))
	defer issuer.Close()
	issuerCA := filepath.Join(root, "issuer.pem")
	savePEM(t, issuerCA, "CERTIFICATE", issuer.Certificate().Raw)
	cfg := configFile(t, root, map[string]any{"tls": map[string]any{"cert_file": cert, "key_file": keyFile}, "oauth": map[string]any{"resource": base + "/mcp", "issuer": issuer.URL, "jwks_url": issuer.URL + "/jwks", "subject": "owner", "scopes": []string{"rn:control"}}, "jwks_ca_file": issuerCA})
	roots := x509.NewCertPool()
	caBytes, _ := os.ReadFile(pki.caFile)
	roots.AppendCertsFromPEM(caBytes)
	tr := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: roots}}
	defer tr.CloseIdleConnections()
	httpClient := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	args := []string{"serve", "--config", cfg, "--state", filepath.Join(root, "state"), "--node", "cli", "--root", root, "--listen", address}
	startProcess(t, args, base, httpClient)
	r, err := httpClient.Post(base+"/mcp", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode != 401 || !strings.Contains(r.Header.Get("WWW-Authenticate"), "resource_metadata=") {
		t.Fatal("CLI endpoint not protected", r.StatusCode)
	}
	r, err = httpClient.Get(base + "/.well-known/oauth-protected-resource/mcp")
	if err != nil {
		t.Fatal(err)
	}
	metadata, _ := io.ReadAll(r.Body)
	r.Body.Close()
	if r.StatusCode != 200 || !strings.Contains(string(metadata), base+"/mcp") {
		t.Fatal("CLI discovery missing")
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.EdDSA, Key: jose.JSONWebKey{Key: key, KeyID: "cli-key"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := jwt.Signed(signer).Claims(jwt.Claims{Issuer: issuer.URL, Subject: "owner", Audience: jwt.Audience{base + "/mcp"}, Expiry: jwt.NewNumericDate(time.Now().Add(time.Minute))}).Claims(map[string]any{"scope": "rn:control"}).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	s := connect(t, base+"/mcp", &http.Client{Transport: bearerTransport{base: tr, token: raw}})
	opened := call(t, s, "workspace_open", map[string]any{"path": root, "operation_id": "cli-open"})
	w := opened["work"].(map[string]any)["work_id"].(string)
	job := call(t, s, "exec", map[string]any{"work_id": w, "operation_id": "cli-run", "command": "printf cli-authenticated", "wait_ms": 300})
	if r := await(t, s, w, job["job_id"].(string)); r["output"] != "cli-authenticated" {
		t.Fatal(r)
	}
}
func TestServeCLIMutualTLS(t *testing.T) {
	pki := makePKI(t)
	root := t.TempDir()
	address := freeAddress(t)
	base := "https://" + address
	cert, key := pki.issue(t, "mtls-node", "spiffe://rn-next/node/cli", true)
	cfg := configFile(t, root, map[string]any{"tls": map[string]any{"cert_file": cert, "key_file": key, "client_ca_file": pki.caFile, "client_uri": "spiffe://rn-next/gateway/main"}, "allowed_host": address})
	roots := x509.NewCertPool()
	caBytes, _ := os.ReadFile(pki.caFile)
	roots.AppendCertsFromPEM(caBytes)
	pair, err := tls.LoadX509KeyPair(pki.clientCert, pki.clientKey)
	if err != nil {
		t.Fatal(err)
	}
	tr := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: roots, Certificates: []tls.Certificate{pair}}}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	startProcess(t, []string{"serve", "--config", cfg, "--state", filepath.Join(root, "state"), "--node", "cli", "--root", root, "--listen", address}, base, client)
	s := connect(t, base+"/mcp", client)
	ctx := call(t, s, "context", map[string]any{})
	if ctx["node_id"] != "cli" || ctx["instance_id"] == "" {
		t.Fatal(ctx)
	}
	anonymousTr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13}}
	defer anonymousTr.CloseIdleConnections()
	if r, err := (&http.Client{Transport: anonymousTr, Timeout: 2 * time.Second}).Get(base + "/healthz"); err == nil {
		r.Body.Close()
		t.Fatal("CLI accepted missing client certificate")
	}
}
