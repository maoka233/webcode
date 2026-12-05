package transport

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"webcode/internal/node"
)

func TestEvidenceManifestMatchesRegisteredAnnotations(t *testing.T) {
	f := setup(t)
	one := call(t, f.session, "context", map[string]any{})
	two := call(t, f.session, "context", map[string]any{})
	a := one["tool_manifest"].(map[string]any)
	b := two["tool_manifest"].(map[string]any)
	if a["count"] != float64(13) || a["read_only_count"] != float64(5) || a["toolset_sha256"] != b["toolset_sha256"] {
		t.Fatalf("unstable manifest: %#v", a)
	}
	if !strings.Contains(a["client_visibility"].(string), "unknown") {
		t.Fatal("server claims client visibility")
	}
	tools, err := f.session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	surface := []toolSurface{}
	for _, tool := range tools.Tools {
		surface = append(surface, toolSurface{tool.Name, tool.Annotations.ReadOnlyHint, *tool.Annotations.DestructiveHint, *tool.Annotations.OpenWorldHint, tool.Annotations.IdempotentHint})
		if tool.Name == "context" {
			data, _ := json.Marshal(tool.InputSchema)
			var schema map[string]any
			if err := json.Unmarshal(data, &schema); err != nil {
				t.Fatal(err)
			}
			props := schema["properties"].(map[string]any)
			if len(props) != 3 || props["detail"] == nil || props["query"] == nil || props["node_id"] == nil {
				t.Fatalf("old input schema changed: %s", data)
			}
			if !tool.Annotations.ReadOnlyHint {
				t.Fatal("context recovery became a write")
			}
		}
	}
	sort.Slice(surface, func(i, j int) bool { return surface[i].Name < surface[j].Name })
	data, _ := json.Marshal(surface)
	h := sha256.Sum256(data)
	if a["toolset_sha256"] != hex.EncodeToString(h[:]) {
		t.Fatal("manifest diverged from tools/list")
	}
	if len(RecoveryInstructions) > 512 {
		t.Fatal("recovery rules no longer fit the instruction prefix")
	}
	if one["trace"].(map[string]any)["request_id"] == two["trace"].(map[string]any)["request_id"] {
		t.Fatal("distinct requests share an invented receipt")
	}
}

// This wrapper simulates a client exposing only the five read tools. It does
// not claim to reproduce a ChatGPT platform permission/visibility failure.
func onlyReadCall(t *testing.T, s *mcp.ClientSession, name string, args any) map[string]any {
	t.Helper()
	switch name {
	case "context", "read", "search", "job_read", "computer_observe":
	default:
		t.Fatalf("write tool used during read-only recovery: %s", name)
	}
	return call(t, s, name, args)
}

func TestEvidenceLostResponseRecoveredUsingOnlyReadTools(t *testing.T) {
	unixOnly(t)
	f := setup(t)
	w := newWork(t, f, "open")
	args := map[string]any{"work_id": w, "operation_id": "lost-receipt", "command": "sleep 0.4; printf 'ONE\\n' >> once.txt", "wait_ms": 5000}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := f.session.CallTool(ctx, &mcp.CallToolParams{Name: "exec", Arguments: args})
		done <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var count int
		if err := f.n.DB.QueryRow("SELECT COUNT(*) FROM operations WHERE id='lost-receipt'").Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("operation never admitted")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected lost foreground response")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancel did not return")
	}
	reader := connect(t, f.http.URL+"/mcp")
	var before int
	if err := f.n.DB.QueryRow("SELECT COUNT(*) FROM operations").Scan(&before); err != nil {
		t.Fatal(err)
	}
	recovered := onlyReadCall(t, reader, "context", map[string]any{"query": "operation:lost-receipt"})
	op := recovered["selected_operation"].(map[string]any)
	j := op["job_id"].(string)
	if op["work_id"] != w || len(op["origin_request_id"].(string)) != 32 {
		t.Fatalf("lost origin: %#v", op)
	}
	result := onlyReadCall(t, reader, "job_read", map[string]any{"work_id": w, "job_id": j, "cursor": 0, "wait_ms": 5000})
	if result["successful"] != true || result["exit_code"] != float64(0) || result["operation_id"] != "lost-receipt" || result["origin_request_id"] != op["origin_request_id"] {
		t.Fatalf("wrong job result: %#v", result)
	}
	otherReader := connect(t, f.http.URL+"/mcp")
	again := onlyReadCall(t, otherReader, "job_read", map[string]any{"work_id": w, "job_id": j, "cursor": 0})
	if again["output"] != result["output"] {
		t.Fatal("reader consumed output")
	}
	work := onlyReadCall(t, otherReader, "context", map[string]any{"query": "work:" + w})
	if work["read_only_recovery"] != true {
		t.Fatal("wrong recovery mode")
	}
	var after int
	if err := f.n.DB.QueryRow("SELECT COUNT(*) FROM operations").Scan(&after); err != nil || before != after {
		t.Fatal("read-only recovery created operations")
	}
	replayed := call(t, reader, "exec", args)
	if replayed["job_id"] != j || replayed["origin_request_id"] != op["origin_request_id"] {
		t.Fatal("replay changed job or original request")
	}
	if replayed["trace"].(map[string]any)["request_id"] == op["origin_request_id"] {
		t.Fatal("current request confused with original submission")
	}
	data, err := os.ReadFile(filepath.Join(f.root, "project", "once.txt"))
	if err != nil || string(data) != "ONE\n" {
		t.Fatalf("command repeated or incomplete: %q %v", data, err)
	}
}

func TestEvidenceErrorIncludesIDsWithoutToolPayload(t *testing.T) {
	f := setup(t)
	w := newWork(t, f, "open")
	r, out, err := invoke(f.session, "write", map[string]any{"work_id": w, "operation_id": "bad-write", "path": "missing.txt", "content": "PRIVATE-PAYLOAD", "expected_sha256": strings.Repeat("a", 64)})
	if err != nil || !r.IsError {
		t.Fatalf("expected write error: %#v %v", out, err)
	}
	trace := out["trace"].(map[string]any)
	if trace["work_id"] != w || trace["operation_id"] != "bad-write" || len(trace["request_id"].(string)) != 32 {
		t.Fatalf("lost error identity %#v", trace)
	}
	encoded, _ := json.Marshal(trace)
	if strings.Contains(string(encoded), "PRIVATE-PAYLOAD") || !strings.Contains(string(encoded), "unconfirmed") {
		t.Fatal("trace leaked content or fabricated delivery")
	}
	ids := inputIdentity(node.ExecInput{WorkID: w, OperationID: "safe-id", Command: "PRIVATE-COMMAND"})
	encoded, _ = json.Marshal(ids)
	if strings.Contains(string(encoded), "PRIVATE-COMMAND") {
		t.Fatal("command logged in identity")
	}
	recovered := call(t, f.session, "context", map[string]any{"query": "operation:bad-write"})
	if recovered["selected_operation"].(map[string]any)["outcome_status"] != "recorded_error" {
		t.Fatal("write failure reported as success")
	}
}
