package gateway_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"image"
	"image/png"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"webcode/internal/gateway"
	"webcode/internal/node"
	"webcode/internal/security"
	"webcode/internal/transport"
)

var testBinary string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "webcode-gateway-binary-")
	if err != nil {
		panic(err)
	}
	testBinary = filepath.Join(dir, "webcode")
	if runtime.GOOS == "windows" {
		testBinary += ".exe"
	}
	args := []string{"build", "-o", testBinary}
	if os.Getenv("RN_NEXT_RUNNER_RACE") == "1" {
		args = append(args, "-race")
	}
	args = append(args, "../../cmd/webcode")
	build := exec.Command("go", args...)
	build.Stdout = os.Stderr
	build.Stderr = os.Stderr
	if err = build.Run(); err != nil {
		os.RemoveAll(dir)
		os.Exit(1)
	}
	status := m.Run()
	os.RemoveAll(dir)
	os.Exit(status)
}

type testNode struct {
	n      *node.Node
	http   *httptest.Server
	root   string
	config gateway.NodeConfig
	leaked atomic.Bool
	writes atomic.Int32
}

func makeNode(t *testing.T, id string, pki *testPKI) *testNode {
	t.Helper()
	root := t.TempDir()
	project := filepath.Join(root, "project")
	if err := os.Mkdir(project, 0700); err != nil {
		t.Fatal(err)
	}
	n, err := node.Open(node.Config{StateDir: filepath.Join(root, "state"), NodeID: id, Root: root, Executable: testBinary})
	if err != nil {
		t.Fatal(err)
	}
	f := &testNode{n: n, root: project}
	handler := transport.Handler(n)
	f.http = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			f.leaked.Store(true)
		}
		handler.ServeHTTP(w, r)
	}))
	f.config = gateway.NodeConfig{NodeID: id, InstanceID: n.InstanceID, AllowLoopbackHTTP: true}
	if pki == nil {
		f.http.Start()
	} else {
		cert, key := pki.issue(t, id, "spiffe://rn-next/node/"+id, true)
		cfg, err := security.ServerTLS(cert, key, pki.caFile, "spiffe://rn-next/gateway/main")
		if err != nil {
			t.Fatal(err)
		}
		f.http.TLS = cfg
		f.http.StartTLS()
		f.config.AllowLoopbackHTTP = false
		f.config.TLS = &security.TLSClientConfig{CAFile: pki.caFile, CertFile: pki.clientCert, KeyFile: pki.clientKey, ServerName: "localhost", ServerURI: "spiffe://rn-next/node/" + id}
	}
	f.config.Endpoint = f.http.URL + "/mcp"
	t.Cleanup(func() { f.http.Close(); n.Close() })
	return f
}
func connect(t *testing.T, endpoint string, client *http.Client) *mcp.ClientSession {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c := mcp.NewClient(&mcp.Implementation{Name: "gateway-test", Version: "1"}, nil)
	s, err := c.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: client, DisableStandaloneSSE: true, MaxRetries: -1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}
func invoke(s *mcp.ClientSession, name string, args any) (*mcp.CallToolResult, map[string]any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	r, err := s.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return nil, nil, err
	}
	data, err := json.Marshal(r.StructuredContent)
	if err != nil {
		return r, nil, err
	}
	var out map[string]any
	err = json.Unmarshal(data, &out)
	return r, out, err
}
func call(t *testing.T, s *mcp.ClientSession, name string, args any) map[string]any {
	t.Helper()
	r, out, err := invoke(s, name, args)
	if err != nil {
		t.Fatal(err)
	}
	if r.IsError {
		t.Fatalf("%s: %#v", name, out)
	}
	return out
}
func wantFault(t *testing.T, s *mcp.ClientSession, name string, args any, code string) {
	t.Helper()
	r, out, err := invoke(s, name, args)
	if err != nil {
		t.Fatal(err)
	}
	if !r.IsError || out["error"].(map[string]any)["code"] != code {
		t.Fatalf("want %s, got %#v", code, out)
	}
}
func newGateway(t *testing.T, nodes ...*testNode) (*gateway.Gateway, *httptest.Server, *mcp.ClientSession) {
	t.Helper()
	cfg := gateway.Config{}
	for _, n := range nodes {
		cfg.Nodes = append(cfg.Nodes, n.config)
	}
	g, err := gateway.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	h := httptest.NewServer(transport.HTTPHandler(g, transport.HTTPOptions{Gateway: true}))
	t.Cleanup(func() { h.Close(); g.Close() })
	return g, h, connect(t, h.URL+"/mcp", nil)
}
func openWork(t *testing.T, s *mcp.ClientSession, n *testNode, operation string) string {
	t.Helper()
	r := call(t, s, "workspace_open", map[string]any{"node_id": n.n.NodeID, "path": n.root, "goal": "gateway acceptance", "operation_id": operation})
	w := r["work"].(map[string]any)["work_id"].(string)
	if !strings.HasPrefix(w, "rn1:"+n.n.NodeID+":"+n.n.InstanceID+":") {
		t.Fatalf("not a pinned handle: %s", w)
	}
	return w
}
func await(t *testing.T, s *mcp.ClientSession, w, j string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(12 * time.Second)
	for {
		r := call(t, s, "job_read", map[string]any{"work_id": w, "job_id": j, "wait_ms": 100})
		state := r["state"]
		if state == "succeeded" || state == "failed" || state == "cancelled" || state == "timed_out" {
			return r
		}
		if time.Now().After(deadline) {
			t.Fatalf("job not finished %#v", r)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
func unixOnly(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX execution; Windows native runtime acceptance is separate")
	}
}
func TestGatewayTwoNodeDevelopmentLoop(t *testing.T) {
	unixOnly(t)
	a := makeNode(t, "alpha", nil)
	b := makeNode(t, "beta", nil)
	_, _, s := newGateway(t, a, b)
	tools, err := s.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
	}
	sort.Strings(names)
	if !reflect.DeepEqual(names, transport.ToolNames) {
		t.Fatal(names)
	}
	ctx := call(t, s, "context", map[string]any{})
	if len(ctx["nodes"].([]any)) != 2 {
		t.Fatal(ctx)
	}
	wa := openWork(t, s, a, "same-open")
	wb := openWork(t, s, b, "same-open")
	call(t, s, "write", map[string]any{"work_id": wa, "operation_id": "same-write", "path": "answer.txt", "content": "41\n"})
	call(t, s, "write", map[string]any{"work_id": wb, "operation_id": "same-write", "path": "answer.txt", "content": "99\n"})
	j := call(t, s, "exec", map[string]any{"work_id": wa, "operation_id": "test-before", "command": "test \"$(cat answer.txt)\" = 42", "wait_ms": 500})
	if r := await(t, s, wa, j["job_id"].(string)); r["exit_code"] != float64(1) {
		t.Fatal(r)
	}
	read := call(t, s, "read", map[string]any{"work_id": wa, "path": "answer.txt"})
	call(t, s, "edit", map[string]any{"work_id": wa, "operation_id": "fix", "path": "answer.txt", "expected_sha256": read["sha256"], "old": "41", "new": "42"})
	j = call(t, s, "exec", map[string]any{"work_id": wa, "operation_id": "test-after", "command": "test \"$(cat answer.txt)\" = 42", "wait_ms": 500})
	if r := await(t, s, wa, j["job_id"].(string)); r["exit_code"] != float64(0) {
		t.Fatal(r)
	}
	wantFault(t, s, "job_read", map[string]any{"work_id": wb, "job_id": j["job_id"]}, "job_not_found")
	other, err := os.ReadFile(filepath.Join(b.root, "answer.txt"))
	if err != nil || string(other) != "99\n" {
		t.Fatal("cross-node corruption", err)
	}
	found := call(t, s, "search", map[string]any{"work_id": wa, "query": "42"})
	if len(found["matches"].([]any)) != 1 {
		t.Fatal(found)
	}
	call(t, s, "checkpoint", map[string]any{"work_id": wa, "operation_id": "checkpoint", "summary": "exit 1, exact edit, exit 0", "next_step": "review", "evidence": []string{j["job_id"].(string)}})
	resume := call(t, s, "workspace_open", map[string]any{"work_id": wa})
	if len(resume["checkpoints"].([]any)) != 1 {
		t.Fatal("checkpoint missing")
	}
	// Standard image content, not an encoded text substitute, survives forwarding.
	var picture bytes.Buffer
	png.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 2, 2)))
	os.WriteFile(filepath.Join(a.root, "pixel.png"), picture.Bytes(), 0600)
	r, out, err := invoke(s, "read", map[string]any{"work_id": wa, "path": "pixel.png"})
	if err != nil || r.IsError {
		t.Fatal(out, err)
	}
	images := 0
	for _, content := range r.Content {
		if _, ok := content.(*mcp.ImageContent); ok {
			images++
		}
	}
	if images != 1 {
		t.Fatal("image lost")
	}
}
func TestGatewayRejectsAmbiguousOrRetargetedWork(t *testing.T) {
	a := makeNode(t, "alpha", nil)
	b := makeNode(t, "beta", nil)
	_, _, s := newGateway(t, a, b)
	wantFault(t, s, "workspace_open", map[string]any{"path": a.root, "operation_id": "missing-node"}, "node_required")
	wantFault(t, s, "context", map[string]any{"node_id": "not-registered"}, "node_not_registered")
	w := openWork(t, s, a, "open")
	wantFault(t, s, "workspace_open", map[string]any{"work_id": w, "node_id": "beta"}, "node_mismatch")
	local := strings.Split(w, ":")[3]
	wantFault(t, s, "read", map[string]any{"work_id": local, "path": "x"}, "invalid_work_handle")
	changed := strings.Replace(w, a.n.InstanceID, b.n.InstanceID, 1)
	wantFault(t, s, "write", map[string]any{"work_id": changed, "path": "x", "content": "bad", "operation_id": "bad"}, "node_instance_mismatch")
	if _, err := os.Stat(filepath.Join(a.root, "x")); !os.IsNotExist(err) {
		t.Fatal("wrong-instance write reached node")
	}
}
func TestGatewayOfflineDoesNotRemoveToolsOrBreakOtherNodes(t *testing.T) {
	a := makeNode(t, "alpha", nil)
	b := makeNode(t, "beta", nil)
	_, _, s := newGateway(t, a, b)
	wa := openWork(t, s, a, "oa")
	wb := openWork(t, s, b, "ob")
	a.http.Close()
	ctx := call(t, s, "context", map[string]any{})
	entries := ctx["nodes"].([]any)
	if entries[0].(map[string]any)["status"] != "unavailable" || entries[1].(map[string]any)["status"] != "ready" {
		t.Fatal(ctx)
	}
	tools, err := s.ListTools(context.Background(), nil)
	if err != nil || len(tools.Tools) != 13 {
		t.Fatal("tools changed after node offline", err)
	}
	wantFault(t, s, "write", map[string]any{"work_id": wa, "operation_id": "offline", "path": "no", "content": "no"}, "node_transport_error")
	call(t, s, "write", map[string]any{"work_id": wb, "operation_id": "online", "path": "yes", "content": "yes"})
}
func TestGatewayChecksInstanceOnEveryRequest(t *testing.T) {
	a := makeNode(t, "alpha", nil)
	replacement := makeNode(t, "alpha", nil)
	var active atomic.Pointer[node.Node]
	active.Store(a.n)
	switcher := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { transport.Handler(active.Load()).ServeHTTP(w, r) }))
	defer switcher.Close()
	entry := a.config
	entry.Endpoint = switcher.URL + "/mcp"
	g, err := gateway.New(gateway.Config{Nodes: []gateway.NodeConfig{entry}})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	h := httptest.NewServer(transport.HTTPHandler(g, transport.HTTPOptions{Gateway: true}))
	defer h.Close()
	s := connect(t, h.URL+"/mcp", nil)
	work := openWork(t, s, a, "open")
	active.Store(replacement.n)
	wantFault(t, s, "write", map[string]any{"work_id": work, "operation_id": "no-retarget", "path": "bad", "content": "bad"}, "node_instance_mismatch")
	var count int
	replacement.n.DB.QueryRow("SELECT COUNT(*) FROM operations").Scan(&count)
	if count != 0 {
		t.Fatal("replacement received operation")
	}
	active.Store(a.n)
	call(t, s, "write", map[string]any{"work_id": work, "operation_id": "after-return", "path": "good", "content": "good"})
}
func TestGatewayConcurrentRetryAndStdinCancel(t *testing.T) {
	unixOnly(t)
	a := makeNode(t, "alpha", nil)
	_, _, s := newGateway(t, a)
	w := openWork(t, s, a, "open")
	args := map[string]any{"work_id": w, "operation_id": "once", "command": "printf 1 >> marker; sleep 0.3"}
	var wg sync.WaitGroup
	ids := make(chan string, 8)
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, out, err := invoke(s, "exec", args)
			if err != nil {
				errs <- err
			} else if r.IsError {
				errs <- fmt.Errorf("%v", out)
			} else {
				ids <- out["job_id"].(string)
			}
		}()
	}
	wg.Wait()
	close(ids)
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	var id string
	for x := range ids {
		if id != "" && x != id {
			t.Error("duplicate job")
		}
		id = x
	}
	if t.Failed() {
		t.FailNow()
	}
	await(t, s, w, id)
	data, err := os.ReadFile(filepath.Join(a.root, "marker"))
	if err != nil || string(data) != "1" {
		t.Fatal("repeated side effect", string(data), err)
	}
	j := call(t, s, "exec", map[string]any{"work_id": w, "operation_id": "interactive", "command": "read line; printf '%s' \"$line\"", "interactive": true})
	call(t, s, "job_input", map[string]any{"work_id": w, "job_id": j["job_id"], "operation_id": "input", "text": "hello\n"})
	if done := await(t, s, w, j["job_id"].(string)); done["output"] != "hello" {
		t.Fatal(done)
	}
	j = call(t, s, "exec", map[string]any{"work_id": w, "operation_id": "cancel", "command": "sleep 30"})
	call(t, s, "job_cancel", map[string]any{"work_id": w, "job_id": j["job_id"], "operation_id": "stop"})
	if done := await(t, s, w, j["job_id"].(string)); done["state"] != "cancelled" {
		t.Fatal(done)
	}
}

type testPKI struct {
	root, caFile, clientCert, clientKey string
	ca                                  *x509.Certificate
	key                                 ed25519.PrivateKey
}

func savePEM(t *testing.T, path, typ string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: data}), 0600); err != nil {
		t.Fatal(err)
	}
}
func makePKI(t *testing.T) *testPKI {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "RN test CA"}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, template, template, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	p := &testPKI{root: root, ca: ca, key: key, caFile: filepath.Join(root, "ca.pem")}
	savePEM(t, p.caFile, "CERTIFICATE", der)
	p.clientCert, p.clientKey = p.issue(t, "gateway-client", "spiffe://rn-next/gateway/main", false)
	return p
}
func (p *testPKI) issue(t *testing.T, name, uri string, server bool) (string, string) {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(uri)
	template := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: name}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, URIs: []*url.URL{u}}
	if server {
		template.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		template.DNSNames = []string{"localhost"}
		template.IPAddresses = []net.IP{net.ParseIP("127.0.0.1")}
	} else {
		template.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	}
	der, err := x509.CreateCertificate(rand.Reader, template, p.ca, pub, p.key)
	if err != nil {
		t.Fatal(err)
	}
	private, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPath, keyPath := filepath.Join(p.root, name+".pem"), filepath.Join(p.root, name+".key")
	savePEM(t, certPath, "CERTIFICATE", der)
	savePEM(t, keyPath, "PRIVATE KEY", private)
	return certPath, keyPath
}

type bearerTransport struct {
	base  http.RoundTripper
	token string
}

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c := r.Clone(r.Context())
	c.Header = r.Header.Clone()
	c.Header.Set("Authorization", "Bearer "+b.token)
	return b.base.RoundTrip(c)
}
func TestOAuthGatewayToMutualTLSNodes(t *testing.T) {
	unixOnly(t)
	pki := makePKI(t)
	a := makeNode(t, "alpha", pki)
	b := makeNode(t, "beta", pki)
	g, err := gateway.New(gateway.Config{Nodes: []gateway.NodeConfig{a.config, b.config}})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	issuer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: pub, KeyID: "test-key", Use: "sig", Algorithm: "EdDSA"}}})
	}))
	defer issuer.Close()
	h := httptest.NewUnstartedServer(nil)
	resourceURL := "https://" + h.Listener.Addr().String() + "/mcp"
	auth, err := security.NewResourceServer(security.OAuthConfig{Resource: resourceURL, Issuer: issuer.URL, JWKSURL: issuer.URL + "/jwks", Subject: "owner", Scopes: []string{"rn:control"}}, issuer.Client())
	if err != nil {
		t.Fatal(err)
	}
	h.Config.Handler = transport.HTTPHandler(g, transport.HTTPOptions{Gateway: true, OAuth: auth, AllowedHost: h.Listener.Addr().String()})
	h.StartTLS()
	defer h.Close()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.EdDSA, Key: jose.JSONWebKey{Key: key, KeyID: "test-key"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := jwt.Signed(signer).Claims(jwt.Claims{Issuer: issuer.URL, Subject: "owner", Audience: jwt.Audience{resourceURL}, Expiry: jwt.NewNumericDate(time.Now().Add(time.Minute))}).Claims(map[string]any{"scope": "rn:control"}).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	client := h.Client()
	res, err := client.Post(resourceURL, "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 401 {
		t.Fatal("anonymous gateway accepted", res.StatusCode)
	}
	metadata, err := client.Get(h.URL + "/.well-known/oauth-protected-resource/mcp")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(metadata.Body)
	metadata.Body.Close()
	if !bytes.Contains(body, []byte(resourceURL)) {
		t.Fatal("metadata unreachable")
	}
	authenticated := &http.Client{Transport: bearerTransport{base: client.Transport, token: raw}}
	s := connect(t, resourceURL, authenticated)
	ctx := call(t, s, "context", map[string]any{})
	for _, entry := range ctx["nodes"].([]any) {
		if entry.(map[string]any)["status"] != "ready" {
			t.Fatal(ctx)
		}
	}
	for _, n := range []*testNode{a, b} {
		w := openWork(t, s, n, "auth-open")
		j := call(t, s, "exec", map[string]any{"work_id": w, "operation_id": "auth-exec", "command": "printf authenticated", "wait_ms": 300})
		if done := await(t, s, w, j["job_id"].(string)); done["output"] != "authenticated" {
			t.Fatal(done)
		}
		if n.leaked.Load() {
			t.Fatal("incoming bearer token leaked to node")
		}
	}
	// The TLS client's configured identity, not the browser bearer token, is required.
	bad := a.config
	copyTLS := *a.config.TLS
	copyTLS.ServerURI = "spiffe://rn-next/node/beta"
	bad.TLS = &copyTLS
	wrong, err := gateway.New(gateway.Config{Nodes: []gateway.NodeConfig{bad}})
	if err != nil {
		t.Fatal(err)
	}
	defer wrong.Close()
	if _, err = wrong.Context(context.Background(), node.ContextInput{NodeID: "alpha"}); err == nil {
		t.Fatal("wrong node certificate accepted")
	}
}

// Keep imports used by external-process acceptance helpers in this package.
var _ = tls.VersionTLS13
