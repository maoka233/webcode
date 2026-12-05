package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"webcode/internal/node"
)

var testBinary string

func TestMain(m *testing.M) {
	dir, e := os.MkdirTemp("", "webcode-e2e-binary-")
	if e != nil {
		panic(e)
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
	if e = build.Run(); e != nil {
		fmt.Fprintln(os.Stderr, e)
		os.RemoveAll(dir)
		os.Exit(1)
	}
	status := m.Run()
	os.RemoveAll(dir)
	os.Exit(status)
}

type fixture struct {
	n       *node.Node
	http    *httptest.Server
	session *mcp.ClientSession
	root    string
}

func connect(t *testing.T, url string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "webcode-test", Version: "1"}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s, e := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: url}, nil)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { s.Close() })
	return s
}
func setup(t *testing.T) *fixture {
	t.Helper()
	root := t.TempDir()
	n, e := node.Open(node.Config{StateDir: filepath.Join(root, "state"), NodeID: "integration", Root: root, Executable: testBinary})
	if e != nil {
		t.Fatal(e)
	}
	h := httptest.NewServer(Handler(n))
	t.Cleanup(func() { h.Close(); n.Close() })
	return &fixture{n: n, http: h, session: connect(t, h.URL+"/mcp"), root: root}
}
func invoke(s *mcp.ClientSession, name string, args any) (*mcp.CallToolResult, map[string]any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r, e := s.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if e != nil {
		return nil, nil, e
	}
	b, e := json.Marshal(r.StructuredContent)
	if e != nil {
		return nil, nil, e
	}
	var out map[string]any
	e = json.Unmarshal(b, &out)
	return r, out, e
}
func call(t *testing.T, s *mcp.ClientSession, name string, args any) map[string]any {
	t.Helper()
	r, out, e := invoke(s, name, args)
	if e != nil {
		t.Fatal(e)
	}
	if r.IsError {
		t.Fatalf("%s failed: %#v", name, out)
	}
	return out
}
func wantError(t *testing.T, s *mcp.ClientSession, name string, args any, code string) {
	t.Helper()
	r, out, e := invoke(s, name, args)
	if e != nil {
		t.Fatal(e)
	}
	if !r.IsError {
		t.Fatalf("wanted %s, got %#v", code, out)
	}
	if out["error"].(map[string]any)["code"] != code {
		t.Fatalf("wrong error %#v", out)
	}
}
func newWork(t *testing.T, f *fixture, op string) string {
	t.Helper()
	path := filepath.Join(f.root, "project")
	if e := os.MkdirAll(path, 0755); e != nil {
		t.Fatal(e)
	}
	r := call(t, f.session, "workspace_open", map[string]any{"path": path, "goal": "integration development", "operation_id": op})
	return r["work"].(map[string]any)["work_id"].(string)
}
func await(t *testing.T, s *mcp.ClientSession, w, j string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(12 * time.Second)
	for {
		r := call(t, s, "job_read", map[string]any{"work_id": w, "job_id": j, "wait_ms": 300})
		state := r["state"].(string)
		if state == "succeeded" || state == "failed" || state == "cancelled" || state == "timed_out" {
			return r
		}
		if time.Now().After(deadline) {
			t.Fatalf("job did not finish: %#v", r)
		}
		time.Sleep(25 * time.Millisecond)
	}
}
func unixOnly(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX command acceptance requires native Unix; Windows build is a separate check")
	}
}

func TestStableToolContract(t *testing.T) {
	f := setup(t)
	r, e := f.session.ListTools(context.Background(), nil)
	if e != nil {
		t.Fatal(e)
	}
	names := []string{}
	for _, tool := range r.Tools {
		names = append(names, tool.Name)
		if tool.Name == "exec" && (tool.Annotations.ReadOnlyHint || tool.Annotations.DestructiveHint == nil || !*tool.Annotations.DestructiveHint) {
			t.Fatal("exec annotations hide side effects")
		}
	}
	sort.Strings(names)
	if !reflect.DeepEqual(names, ToolNames) {
		t.Fatalf("tools=%v", names)
	}
	w := newWork(t, f, "open")
	_ = w
	f.session.Close()
	other := connect(t, f.http.URL+"/mcp")
	again, e := other.ListTools(context.Background(), nil)
	if e != nil || len(again.Tools) != len(ToolNames) {
		t.Fatal("tool directory changed across connections", e)
	}
	wantError(t, other, "read", map[string]any{"work_id": "missing", "path": "anything"}, "work_not_found")
}
func TestActualDevelopmentLoop(t *testing.T) {
	unixOnly(t)
	f := setup(t)
	w := newWork(t, f, "open")
	call(t, f.session, "write", map[string]any{"work_id": w, "operation_id": "test-file", "path": "check.sh", "content": "test \"$(cat answer.txt)\" = 42\n"})
	call(t, f.session, "write", map[string]any{"work_id": w, "operation_id": "bad-answer", "path": "answer.txt", "content": "41\n"})
	first := call(t, f.session, "exec", map[string]any{"work_id": w, "operation_id": "test-before", "command": "sh check.sh", "wait_ms": 1000})
	before := await(t, f.session, w, first["job_id"].(string))
	if before["exit_code"] != float64(1) || before["successful"] != false {
		t.Fatalf("failing test was misreported %#v", before)
	}
	read := call(t, f.session, "read", map[string]any{"work_id": w, "path": "answer.txt"})
	call(t, f.session, "edit", map[string]any{"work_id": w, "operation_id": "fix-answer", "path": "answer.txt", "expected_sha256": read["sha256"], "old": "41", "new": "42"})
	afterJob := call(t, f.session, "exec", map[string]any{"work_id": w, "operation_id": "test-after", "command": "sh check.sh", "wait_ms": 1000})
	after := await(t, f.session, w, afterJob["job_id"].(string))
	if after["exit_code"] != float64(0) || after["successful"] != true {
		t.Fatalf("fixed test failed %#v", after)
	}
	found := call(t, f.session, "search", map[string]any{"work_id": w, "query": "42", "path": "answer.txt"})
	if len(found["matches"].([]any)) != 1 {
		t.Fatalf("search %#v", found)
	}
	call(t, f.session, "checkpoint", map[string]any{"work_id": w, "operation_id": "save", "summary": "Reproduced exit 1, changed 41 to 42, verified exit 0", "next_step": "Review diff", "evidence": []string{after["job_id"].(string)}})
	f.session.Close()
	s := connect(t, f.http.URL+"/mcp")
	resume := call(t, s, "workspace_open", map[string]any{"work_id": w})
	if len(resume["checkpoints"].([]any)) != 1 {
		t.Fatal("checkpoint not restored")
	}
}
func TestConcurrentRetriesCreateOneJob(t *testing.T) {
	unixOnly(t)
	f := setup(t)
	w := newWork(t, f, "open")
	args := map[string]any{"work_id": w, "operation_id": "one-execution", "command": "printf run >> marker; sleep 0.3"}
	var group sync.WaitGroup
	ids := make(chan string, 8)
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		group.Add(1)
		go func() {
			defer group.Done()
			r, out, e := invoke(f.session, "exec", args)
			if e != nil {
				errs <- e
				return
			}
			if r.IsError {
				errs <- fmt.Errorf("tool error: %#v", out)
				return
			}
			ids <- out["job_id"].(string)
		}()
	}
	group.Wait()
	close(ids)
	close(errs)
	for e := range errs {
		t.Error(e)
	}
	if t.Failed() {
		return
	}
	first := ""
	for j := range ids {
		if first == "" {
			first = j
		}
		if first != j {
			t.Fatal("duplicate execution handles")
		}
	}
	r := await(t, f.session, w, first)
	if r["state"] != "succeeded" {
		t.Fatal(r)
	}
	marker, e := os.ReadFile(filepath.Join(f.root, "project/marker"))
	if e != nil || string(marker) != "run" {
		t.Fatalf("duplicate side effect %q %v", marker, e)
	}
	args["command"] = "printf different"
	wantError(t, f.session, "exec", args, "operation_conflict")
}
func TestStdinAndCancellation(t *testing.T) {
	unixOnly(t)
	f := setup(t)
	w := newWork(t, f, "open")
	j := call(t, f.session, "exec", map[string]any{"work_id": w, "operation_id": "read-line", "command": "read -r line; printf 'got:%s\\n' \"$line\"", "interactive": true})["job_id"].(string)
	in := map[string]any{"work_id": w, "job_id": j, "operation_id": "stdin-1", "text": "hello\n"}
	call(t, f.session, "job_input", in)
	call(t, f.session, "job_input", in)
	r := await(t, f.session, w, j)
	if r["state"] != "succeeded" || r["output"] != "got:hello\n" || len(r["inputs"].([]any)) != 1 {
		t.Fatalf("stdin failed %#v", r)
	}
	j = call(t, f.session, "exec", map[string]any{"work_id": w, "operation_id": "long-job", "command": "sleep 30", "timeout_ms": 60000})["job_id"].(string)
	cancel := call(t, f.session, "job_cancel", map[string]any{"work_id": w, "job_id": j, "operation_id": "cancel-1"})
	if cancel["cancellation_requested"] != true {
		t.Fatal(cancel)
	}
	r = await(t, f.session, w, j)
	if r["state"] != "cancelled" || r["successful"] != false {
		t.Fatalf("cancel false success %#v", r)
	}
}
func TestCommandTimeout(t *testing.T) {
	unixOnly(t)
	f := setup(t)
	w := newWork(t, f, "open")
	j := call(t, f.session, "exec", map[string]any{"work_id": w, "operation_id": "timeout", "command": "sleep 30", "timeout_ms": 150})["job_id"].(string)
	r := await(t, f.session, w, j)
	if r["state"] != "timed_out" || r["successful"] != false {
		t.Fatal(r)
	}
}
func TestWorkOwnershipAndWriterLease(t *testing.T) {
	unixOnly(t)
	f := setup(t)
	a := newWork(t, f, "oa")
	b := newWork(t, f, "ob")
	// Hold the lease until an explicit EOF, not a scheduler-dependent sleep.
	running := call(t, f.session, "exec", map[string]any{"work_id": a, "operation_id": "running", "command": "printf ready; IFS= read -r line || :; printf released", "interactive": true, "timeout_ms": 10000})
	j := running["job_id"].(string)
	if running["state"] != "running" {
		t.Fatalf("lease fixture was not active: %#v", running)
	}
	wantError(t, f.session, "job_read", map[string]any{"work_id": b, "job_id": j}, "job_not_found")
	wantError(t, f.session, "write", map[string]any{"work_id": b, "operation_id": "blocked", "path": "other.txt", "content": "no"}, "workspace_busy")
	call(t, f.session, "job_input", map[string]any{"work_id": a, "job_id": j, "operation_id": "release-lease", "close_stdin": true})
	if finished := await(t, f.session, a, j); finished["successful"] != true {
		t.Fatal(finished)
	}
	call(t, f.session, "write", map[string]any{"work_id": b, "operation_id": "after", "path": "other.txt", "content": "allowed"})
}
func TestDisconnectedClientDoesNotCancelJob(t *testing.T) {
	unixOnly(t)
	f := setup(t)
	w := newWork(t, f, "open")
	running := call(t, f.session, "exec", map[string]any{"work_id": w, "operation_id": "detach", "command": "printf ready; IFS= read -r line || :; printf survived", "interactive": true, "timeout_ms": 10000})
	j := running["job_id"].(string)
	if running["state"] != "running" {
		t.Fatalf("disconnect fixture already finished: %#v", running)
	}
	f.session.Close()
	s := connect(t, f.http.URL+"/mcp")
	stillRunning := call(t, s, "job_read", map[string]any{"work_id": w, "job_id": j})
	if stillRunning["state"] != "running" {
		t.Fatalf("disconnect stopped the command: %#v", stillRunning)
	}
	call(t, s, "job_input", map[string]any{"work_id": w, "job_id": j, "operation_id": "resume-eof", "close_stdin": true})
	r := await(t, s, w, j)
	if r["state"] != "succeeded" || r["output"] != "readysurvived" {
		t.Fatal(r)
	}
}
func TestResponseCancellationCanRecoverWithoutReplay(t *testing.T) {
	unixOnly(t)
	f := setup(t)
	w := newWork(t, f, "open")
	args := map[string]any{"work_id": w, "operation_id": "lost-response", "command": "sleep 0.8; printf once >> marker", "wait_ms": 5000}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	_, _ = f.session.CallTool(ctx, &mcp.CallToolParams{Name: "exec", Arguments: args})
	args["wait_ms"] = 0
	retry := call(t, f.session, "exec", args)
	j := retry["job_id"].(string)
	r := await(t, f.session, w, j)
	if r["state"] != "succeeded" {
		t.Fatal(r)
	}
	b, e := os.ReadFile(filepath.Join(f.root, "project/marker"))
	if e != nil || string(b) != "once" {
		t.Fatalf("response retry repeated command %q %v", b, e)
	}
	var total int
	if e = f.n.DB.QueryRow("SELECT COUNT(*) FROM jobs").Scan(&total); e != nil || total != 1 {
		t.Fatalf("job count %d %v", total, e)
	}
}
func TestImageContentAndStructuredErrors(t *testing.T) {
	f := setup(t)
	w := newWork(t, f, "open")
	var data bytes.Buffer
	if e := png.Encode(&data, image.NewRGBA(image.Rect(0, 0, 2, 2))); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(f.root, "project/pixel.png"), data.Bytes(), 0644); e != nil {
		t.Fatal(e)
	}
	r, out, e := invoke(f.session, "read", map[string]any{"work_id": w, "path": "pixel.png"})
	if e != nil || r.IsError {
		t.Fatal(out, e)
	}
	images := 0
	for _, c := range r.Content {
		if img, ok := c.(*mcp.ImageContent); ok && len(img.Data) > 0 {
			images++
		}
	}
	if images != 1 || out["mime_type"] != "image/png" {
		t.Fatalf("no standard image content %#v", out)
	}
}
func TestLegacyStreamableHTTPAndOriginProtection(t *testing.T) {
	f := setup(t)
	for _, test := range []struct{ name, body string }{{"initialize", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"legacy-test","version":"1"}}}`}, {"tools", `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`}} {
		t.Run(test.name, func(t *testing.T) {
			req, _ := http.NewRequest("POST", f.http.URL+"/mcp", strings.NewReader(test.body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set("MCP-Protocol-Version", "2025-06-18")
			r, e := http.DefaultClient.Do(req)
			if e != nil {
				t.Fatal(e)
			}
			defer r.Body.Close()
			b, _ := io.ReadAll(r.Body)
			if r.StatusCode != 200 || bytes.Contains(b, []byte(`"error"`)) {
				t.Fatalf("legacy %d %s", r.StatusCode, b)
			}
			if r.Header.Get("Mcp-Session-Id") != "" {
				t.Fatal("business state must not rely on a transport session")
			}
		})
	}
	req, _ := http.NewRequest("POST", f.http.URL+"/mcp", strings.NewReader(`{}`))
	req.Host = "untrusted.example"
	req.Header.Set("Content-Type", "application/json")
	r, e := http.DefaultClient.Do(req)
	if e != nil {
		t.Fatal(e)
	}
	r.Body.Close()
	if r.StatusCode != 403 {
		t.Fatalf("DNS rebinding request accepted: %d", r.StatusCode)
	}
	req, _ = http.NewRequest("POST", f.http.URL+"/mcp", strings.NewReader(`{}`))
	req.Header.Set("Origin", "https://untrusted.example")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	r, e = http.DefaultClient.Do(req)
	if e != nil {
		t.Fatal(e)
	}
	r.Body.Close()
	if r.StatusCode != 403 {
		t.Fatalf("cross-origin request accepted: %d", r.StatusCode)
	}
}

func TestCanonicalHostDisablesLoopbackRebindingGuard(t *testing.T) {
	root := t.TempDir()
	n, e := node.Open(node.Config{StateDir: filepath.Join(root, "state"), NodeID: "public", Root: root, Executable: testBinary})
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { n.Close() })
	ln, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	srv := &http.Server{Handler: HTTPHandler(n, HTTPOptions{NodeID: n.NodeID, InstanceID: n.InstanceID, AllowedHost: "webcode.example.test"})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close(); ln.Close() })
	post := func(host string) int {
		t.Helper()
		req, _ := http.NewRequest("POST", "http://"+ln.Addr().String()+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"host-test","version":"1"}}}`))
		req.Host = host
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		return r.StatusCode
	}
	if code := post("webcode.example.test"); code != 200 {
		t.Fatalf("canonical Host rejected: %d", code)
	}
	if code := post("untrusted.example"); code != 403 {
		t.Fatalf("unexpected Host accepted: %d", code)
	}
}
func TestStandardStdioTransport(t *testing.T) {
	root := t.TempDir()
	client := mcp.NewClient(&mcp.Implementation{Name: "stdio-test", Version: "1"}, nil)
	cmd := exec.Command(testBinary, "serve", "--stdio", "--state", filepath.Join(root, "state"), "--node", "stdio", "--root", root)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s, e := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	tools, e := s.ListTools(ctx, nil)
	if e != nil || len(tools.Tools) != len(ToolNames) {
		t.Fatalf("stdio tools %v %v", tools, e)
	}
	r := call(t, s, "context", map[string]any{})
	if r["node_id"] != "stdio" {
		t.Fatal(r)
	}
}
func TestExternalFrontendRestartPreservesRunner(t *testing.T) {
	unixOnly(t)
	root := t.TempDir()
	project := filepath.Join(root, "project")
	os.Mkdir(project, 0755)
	state := filepath.Join(root, "state")
	listener, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	address := listener.Addr().String()
	listener.Close()
	endpoint := "http://" + address
	var processes []*exec.Cmd
	start := func() *exec.Cmd {
		t.Helper()
		log, e := os.OpenFile(filepath.Join(root, "frontend.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
		if e != nil {
			t.Fatal(e)
		}
		cmd := exec.Command(testBinary, "serve", "--state", state, "--node", "restart-test", "--root", root, "--listen", address)
		cmd.Stdout = log
		cmd.Stderr = log
		if e = cmd.Start(); e != nil {
			log.Close()
			t.Fatal(e)
		}
		log.Close()
		processes = append(processes, cmd)
		deadline := time.Now().Add(8 * time.Second)
		for {
			client := &http.Client{Timeout: 200 * time.Millisecond}
			r, err := client.Get(endpoint + "/healthz")
			if err == nil {
				r.Body.Close()
				if r.StatusCode == 200 {
					return cmd
				}
			}
			if time.Now().After(deadline) {
				b, _ := os.ReadFile(filepath.Join(root, "frontend.log"))
				t.Fatalf("frontend did not start: %s", b)
			}
			time.Sleep(30 * time.Millisecond)
		}
	}
	t.Cleanup(func() {
		for _, p := range processes {
			if p.ProcessState == nil {
				p.Process.Kill()
				p.Wait()
			}
		}
	})
	first := start()
	s := connect(t, endpoint+"/mcp")
	opened := call(t, s, "workspace_open", map[string]any{"path": project, "goal": "restart acceptance", "operation_id": "open"})
	w := opened["work"].(map[string]any)["work_id"].(string)
	args := map[string]any{"work_id": w, "operation_id": "survive-restart", "command": "printf 'before\\n'; sleep 2; printf 'after\\n'; printf 1 >> marker", "wait_ms": 1000}
	j := call(t, s, "exec", args)
	jid := j["job_id"].(string)
	if j["output"] != "before\n" {
		t.Fatalf("job not running before restart: %#v", j)
	}
	cursor := j["next_cursor"]
	if e = first.Process.Kill(); e != nil {
		t.Fatal(e)
	}
	first.Wait()
	s.Close()
	start()
	resumed := connect(t, endpoint+"/mcp")
	call(t, resumed, "workspace_open", map[string]any{"work_id": w})
	done := await(t, resumed, w, jid)
	if done["state"] != "succeeded" {
		t.Fatalf("job lost on frontend restart: %#v", done)
	}
	incremental := call(t, resumed, "job_read", map[string]any{"work_id": w, "job_id": jid, "cursor": cursor})
	if incremental["output"] != "after\n" {
		t.Fatalf("cursor repeated output %#v", incremental)
	}
	args["wait_ms"] = 0
	retry := call(t, resumed, "exec", args)
	if retry["job_id"] != jid {
		t.Fatal("restart retry started a different job")
	}
	marker, e := os.ReadFile(filepath.Join(project, "marker"))
	if e != nil || string(marker) != "1" {
		t.Fatalf("side effect repeated %q %v", marker, e)
	}
}
