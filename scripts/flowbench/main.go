// flowbench compares identical local MCP coding tasks. It never touches a real
// project or running service. Timings exclude model/cloud latency and setup.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type entry struct {
	Tool  string `json:"tool"`
	MS    int64  `json:"ms"`
	Bytes int    `json:"bytes"`
	Empty bool   `json:"empty,omitempty"`
	Error bool   `json:"error,omitempty"`
}

var records []entry
var measured bool

func must(e error) {
	if e != nil {
		panic(e)
	}
}
func terminal(v map[string]any) bool {
	s := v["state"]
	return s == "succeeded" || s == "failed" || s == "cancelled" || s == "timed_out"
}
func main() {
	binary := flag.String("binary", "", "absolute candidate executable")
	output := flag.String("out", "", "new absolute output directory")
	modern := flag.Bool("modern", false, "use optimized batch and known-rules arguments")
	flag.Parse()
	if !filepath.IsAbs(*binary) || !filepath.IsAbs(*output) {
		panic("absolute paths required")
	}
	must(os.Mkdir(*output, 0700))
	report := map[string]any{"scope": "isolated native Mac loopback MCP; excludes model/cloud latency and fixture setup", "modern": *modern, "binary": *binary}
	defer func() {
		if p := recover(); p != nil {
			report["status"] = "failed"
			report["error"] = fmt.Sprint(p)
		}
		report["calls"] = records
		b, _ := json.MarshalIndent(report, "", "  ")
		must(os.WriteFile(filepath.Join(*output, "report.json"), b, 0600))
		fmt.Println(string(b))
		if report["status"] != "passed" {
			os.Exit(1)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	project := filepath.Join(*output, "project")
	must(os.Mkdir(project, 0700))
	initial := map[string]string{
		"go.mod":          "module flowfixture\n\ngo 1.25.0\n",
		"calc.go":         "package flowfixture\nfunc Add(a,b int) int { return a-b }\nfunc Double(n int) int { return n+n+1 }\n",
		"text.go":         "package flowfixture\nimport \"strings\"\nfunc Clean(s string) string { return strings.ToLower(s) }\nfunc Greeting(s string) string { return \"Hi \"+s }\n",
		"config.go":       "package flowfixture\nconst Workers = 0\nconst Timeout = 0\n",
		"fixture_test.go": "package flowfixture\nimport \"testing\"\nfunc TestAll(t *testing.T){if Add(3,2)!=5||Double(3)!=6||Clean(\" X \")!=\"X\"||Greeting(\"N\")!=\"Hello N\"||Workers!=2||Timeout!=3{t.Fatal(\"fixture failure\")}}\n",
		"AGENTS.md":       "# Fixture rules\n" + strings.Repeat("Preserve the requested behavior; test actual results.\n", 35),
	}
	for p, s := range initial {
		must(os.WriteFile(filepath.Join(project, p), []byte(s), 0600))
	}
	ln, e := net.Listen("tcp", "127.0.0.1:0")
	must(e)
	addr := ln.Addr().String()
	ln.Close()
	log, e := os.OpenFile(filepath.Join(*output, "server.log"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	must(e)
	defer log.Close()
	cmd := exec.Command(*binary, "serve", "--state", filepath.Join(*output, "state"), "--node", "flow-bench", "--root", *output, "--listen", addr)
	cmd.Stdout = log
	cmd.Stderr = log
	must(cmd.Start())
	defer func() { cmd.Process.Signal(os.Interrupt); cmd.Wait() }()
	client := &http.Client{Timeout: time.Second}
	ready := false
	for i := 0; i < 80; i++ {
		r, e := client.Get("http://" + addr + "/healthz")
		if e == nil {
			r.Body.Close()
			if r.StatusCode == 200 {
				ready = true
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !ready {
		panic("server failed to start")
	}
	s, e := mcp.NewClient(&mcp.Implementation{Name: "flowbench", Version: "1"}, nil).Connect(ctx, &mcp.StreamableClientTransport{Endpoint: "http://" + addr + "/mcp"}, nil)
	must(e)
	defer s.Close()
	call := func(tool string, args map[string]any) map[string]any {
		start := time.Now()
		r, e := s.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
		must(e)
		b, e := json.Marshal(r.StructuredContent)
		must(e)
		var v map[string]any
		must(json.Unmarshal(b, &v))
		if measured {
			records = append(records, entry{Tool: tool, MS: time.Since(start).Milliseconds(), Bytes: len(b), Empty: tool == "job_read" && v["output"] == "" && !terminal(v), Error: r.IsError})
		}
		return v
	}
	work := call("workspace_open", map[string]any{"path": project, "goal": "same coding task", "operation_id": "open"})["work"].(map[string]any)["work_id"].(string)
	drain := func(v map[string]any) map[string]any {
		for !terminal(v) || v["has_more"] == true {
			next, _ := v["next_action"].(map[string]any)
			if next == nil {
				panic("unfinished job without continuation")
			}
			args := next["arguments"].(map[string]any)
			v = call("job_read", args)
		}
		return v
	}
	// Identical history establishes payload comparisons without counting setup.
	for i := 0; i < 12; i++ {
		v := call("exec", map[string]any{"work_id": work, "operation_id": fmt.Sprint("history-", i), "command": "printf history", "wait_ms": 1000})
		drain(v)
	}
	for i := 0; i < 5; i++ {
		call("checkpoint", map[string]any{"work_id": work, "operation_id": fmt.Sprint("checkpoint-", i), "summary": strings.Repeat("Earlier completed task. ", 60), "next_step": "Verify actual current state."})
	}
	measured = true
	start := time.Now()
	call("context", map[string]any{"query": "same coding task"})
	baseline := call("workspace_open", map[string]any{"work_id": work})
	known := map[string]string{}
	if rs, ok := baseline["rules"].([]any); ok {
		for _, v := range rs {
			r := v.(map[string]any)
			if h, ok := r["sha256"].(string); ok {
				known[r["path"].(string)] = h
			}
		}
	}
	goexe, e := exec.LookPath("go")
	must(e)
	failed := drain(call("exec", map[string]any{"work_id": work, "operation_id": "failing-test", "command": goexe + " test -count=1 ./...", "wait_ms": 5000}))
	if failed["state"] != "failed" {
		panic("fixture must fail before edits")
	}
	paths := []string{"calc.go", "text.go", "config.go"}
	hashes := map[string]string{}
	if *modern {
		r := call("read", map[string]any{"work_id": work, "files": []any{map[string]any{"path": paths[0]}, map[string]any{"path": paths[1]}, map[string]any{"path": paths[2]}}, "known_rules": known})
		for i, v := range r["files"].([]any) {
			hashes[paths[i]] = v.(map[string]any)["sha256"].(string)
		}
	} else {
		for _, p := range paths {
			r := call("read", map[string]any{"work_id": work, "path": p})
			hashes[p] = r["sha256"].(string)
		}
	}
	changes := [][][2]string{{{"a-b", "a+b"}, {"n+n+1", "n+n"}}, {{"strings.ToLower(s)", "strings.TrimSpace(s)"}, {"\"Hi \"", "\"Hello \""}}, {{"Workers = 0", "Workers = 2"}, {"Timeout = 0", "Timeout = 3"}}}
	if *modern {
		files := []any{}
		for i, p := range paths {
			edits := []any{}
			for _, ch := range changes[i] {
				edits = append(edits, map[string]any{"old": ch[0], "new": ch[1]})
			}
			files = append(files, map[string]any{"path": p, "expected_sha256": hashes[p], "edits": edits})
		}
		r := call("edit", map[string]any{"work_id": work, "operation_id": "batch-fix", "files": files})
		if r["state"] != "applied" {
			panic(fmt.Sprint("batch edit failed: ", r))
		}
	} else {
		for i, p := range paths {
			for j, ch := range changes[i] {
				r := call("edit", map[string]any{"work_id": work, "operation_id": fmt.Sprintf("fix-%d-%d", i, j), "path": p, "expected_sha256": hashes[p], "old": ch[0], "new": ch[1]})
				hashes[p] = r["sha256"].(string)
			}
		}
	}
	passed := drain(call("exec", map[string]any{"work_id": work, "operation_id": "passing-test", "command": goexe + " test -count=1 ./...", "wait_ms": 5000}))
	if passed["successful"] != true {
		panic("actual fixture tests did not pass")
	}
	// Progress and silence expose poll behavior independently of build caches.
	for i, command := range []string{"i=0; while [ $i -lt 12 ]; do printf 'progress %s\\n' \"$i\"; sleep 0.2; i=$((i+1)); done", "sleep 2.4; printf done"} {
		v := drain(call("exec", map[string]any{"work_id": work, "operation_id": fmt.Sprint("wait-", i), "command": command, "wait_ms": 100}))
		if v["successful"] != true {
			panic("wait fixture failed")
		}
	}
	// Deliberate short contention: old clients resubmit, the new client waits
	// once before admission. No command is reexecuted to resolve contention.
	holder := call("exec", map[string]any{"work_id": work, "operation_id": "contention-holder", "command": "sleep .45; printf released", "wait_ms": 1})
	writeArgs := map[string]any{"work_id": work, "operation_id": "contention-write", "path": "admitted.txt", "content": "written exactly once"}
	if *modern {
		writeArgs["lease_wait_ms"] = 2000
	}
	admitted := false
	for attempt := 0; attempt < 40; attempt++ {
		r := call("write", writeArgs)
		if r["error"] == nil {
			admitted = true
			break
		}
		f, ok := r["error"].(map[string]any)
		if !ok || f["code"] != "workspace_busy" {
			panic(fmt.Sprint("unexpected write failure: ", r))
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !admitted {
		panic("contention did not clear")
	}
	drain(holder)
	resume := map[string]any{"work_id": work}
	if *modern {
		resume["known_rules"] = known
	}
	call("workspace_open", resume)
	report["elapsed_ms"] = time.Since(start).Milliseconds()
	report["status"] = "passed"
	report["call_count"] = len(records)
	bytes, empty, errs := 0, 0, 0
	for _, r := range records {
		bytes += r.Bytes
		if r.Empty {
			empty++
		}
		if r.Error {
			errs++
		}
	}
	report["response_bytes"] = bytes
	report["empty_polls"] = empty
	report["tool_errors"] = errs
}
