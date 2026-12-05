// Real external HTTPS node acceptance. Run only with the owner's configuration
// and an explicitly designated, isolated POSIX workspace. No real task replay.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"webcode/internal/config"
	"webcode/internal/node"
	"webcode/internal/security"
	"webcode/internal/transport"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func run() (err error) {
	binary := flag.String("binary", "", "absolute native gateway executable")
	conf := flag.String("config", "", "absolute private gateway config")
	workspace := flag.String("workspace", "", "isolated remote POSIX workspace")
	out := flag.String("out", "", "absolute new report directory")
	flag.Parse()
	if !filepath.IsAbs(*binary) || !filepath.IsAbs(*conf) || !filepath.IsAbs(*out) || !strings.HasPrefix(*workspace, "/") {
		return errors.New("absolute executable/config/output and remote workspace required")
	}
	c, err := config.Load(*conf)
	if err != nil {
		return err
	}
	if c.Gateway == nil || len(c.Gateway.Nodes) != 1 || c.Gateway.Nodes[0].HTTPSAuth == nil {
		return errors.New("acceptance needs exactly one explicit HTTPS-auth node")
	}
	peer := c.Gateway.Nodes[0]
	if err = os.Mkdir(*out, 0700); err != nil {
		return errors.New("report directory exists; inspect the original receipt instead of replaying")
	}
	report := map[string]any{"status": "running", "started": time.Now().UTC(), "endpoint": peer.Endpoint, "node_id": peer.NodeID, "instance_id": peer.InstanceID, "scope": "actual native gateway executable -> public HTTPS -> existing remote node; synthetic isolated POSIX workspace only"}
	var checks []string
	defer func() {
		report["checks"] = checks
		report["finished"] = time.Now().UTC()
		if err != nil {
			report["status"] = "failed"
			report["error"] = err.Error()
		} else {
			report["status"] = "passed"
		}
		data, _ := json.MarshalIndent(report, "", "  ")
		_ = os.WriteFile(filepath.Join(*out, "report.json"), append(data, '\n'), 0600)
		fmt.Println(string(data))
	}()
	pass := func(s string) { checks = append(checks, s); fmt.Println("PASS", s) }
	logfile, err := os.OpenFile(filepath.Join(*out, "gateway.log"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer logfile.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	var session *mcp.ClientSession
	connect := func() error {
		cl := mcp.NewClient(&mcp.Implementation{Name: "cf-native-acceptance", Version: node.Version}, nil)
		cmd := exec.Command(*binary, "gateway", "--stdio", "--config", *conf)
		cmd.Stderr = logfile
		var e error
		session, e = cl.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
		return e
	}
	defer func() {
		if session != nil {
			session.Close()
		}
	}()
	// Separate public transport check; no credentials appear in any URL or output.
	hclient := &http.Client{Timeout: 12 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("unexpected public redirect") }}
	req, _ := http.NewRequestWithContext(ctx, "GET", peer.Endpoint, nil)
	res, e := hclient.Do(req)
	if e != nil {
		return errors.New("public HTTPS endpoint unreachable")
	}
	report["edge_server"] = res.Header.Get("Server")
	report["cf_ray"] = res.Header.Get("Cf-Ray")
	code := res.StatusCode
	res.Body.Close()
	if code != 401 && code != 403 {
		return fmt.Errorf("unauthenticated endpoint returned %d", code)
	}
	pass("public endpoint rejects unauthenticated access")
	credential, e := security.LoadNodeCredential(peer.HTTPSAuth.TokenFile)
	if e != nil {
		return e
	}
	req, _ = http.NewRequestWithContext(ctx, "POST", peer.Endpoint, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"pin-probe","version":"1"}}}`))
	credential.Authorize(req.Header)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(transport.NodeHeader, peer.NodeID)
	req.Header.Set(transport.InstanceHeader, "inst_"+strings.Repeat("0", 32))
	res, e = hclient.Do(req)
	if e != nil {
		return errors.New("public identity check failed")
	}
	code = res.StatusCode
	res.Body.Close()
	if code != 409 {
		return fmt.Errorf("wrong instance returned %d", code)
	}
	pass("correct node credential cannot target a different persisted instance")
	if err = connect(); err != nil {
		return err
	}
	call := func(name string, args any) (map[string]any, error) {
		r, e := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if e != nil {
			return nil, e
		}
		data, e := json.Marshal(r.StructuredContent)
		if e != nil {
			return nil, e
		}
		var v map[string]any
		if e = json.Unmarshal(data, &v); e != nil {
			return nil, e
		}
		if r.IsError {
			return nil, fmt.Errorf("%s failed: %v", name, v["error"])
		}
		return v, nil
	}
	tools, e := session.ListTools(ctx, nil)
	if e != nil {
		return e
	}
	if len(tools.Tools) != len(transport.ToolNames) {
		return errors.New("tool contract changed")
	}
	pass("real gateway exposes all 13 tools")
	v, e := call("context", map[string]any{"node_id": peer.NodeID})
	if e != nil {
		return e
	}
	if v["instance_id"] != peer.InstanceID {
		return errors.New("context identity mismatch")
	}
	report["node_version"] = v["version"]
	pass("gateway reaches the real node over its HTTPS domain")
	v, e = call("workspace_open", map[string]any{"node_id": peer.NodeID, "path": *workspace, "goal": "Isolated Cloudflare node read-write-exec-reconnect acceptance", "operation_id": "cf-029-open"})
	if e != nil {
		return e
	}
	work := v["work"].(map[string]any)["work_id"].(string)
	report["work_id"] = work
	if !strings.HasPrefix(work, "rn1:"+peer.NodeID+":"+peer.InstanceID+":") {
		return errors.New("routed identity lost")
	}
	if _, e = call("write", map[string]any{"work_id": work, "operation_id": "cf-029-write", "path": "answer.txt", "content": "41\n"}); e != nil {
		return e
	}
	wait := func(id string) (map[string]any, error) {
		for {
			j, e := call("job_read", map[string]any{"work_id": work, "job_id": id, "wait_ms": 1000})
			if e != nil {
				return nil, e
			}
			switch j["state"] {
			case "succeeded", "failed", "cancelled", "timed_out":
				return j, nil
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(300 * time.Millisecond):
			}
		}
	}
	j, e := call("exec", map[string]any{"work_id": work, "operation_id": "cf-029-test-before", "command": "test \"$(cat answer.txt)\" = 42", "wait_ms": 1})
	if e != nil {
		return e
	}
	j, e = wait(j["job_id"].(string))
	if e != nil {
		return e
	}
	if j["exit_code"] != float64(1) {
		return errors.New("initial test did not fail honestly")
	}
	pass("actual remote shell test first fails with exit 1")
	v, e = call("read", map[string]any{"work_id": work, "path": "answer.txt"})
	if e != nil {
		return e
	}
	if _, e = call("edit", map[string]any{"work_id": work, "operation_id": "cf-029-edit", "path": "answer.txt", "expected_sha256": v["sha256"], "old": "41", "new": "42"}); e != nil {
		return e
	}
	args := map[string]any{"work_id": work, "operation_id": "cf-029-once", "command": "printf once >> executions.txt; sleep 6; test \"$(cat answer.txt)\" = 42 && printf CF_NODE_OK", "wait_ms": 1, "timeout_ms": 30000}
	j, e = call("exec", args)
	if e != nil {
		return e
	}
	id := j["job_id"].(string)
	report["job_id"] = id
	pass("precise file edit and detached job start pass through real CF")
	session.Close()
	session = nil
	if e = connect(); e != nil {
		return e
	}
	j, e = wait(id)
	if e != nil {
		return e
	}
	if j["exit_code"] != float64(0) || !strings.Contains(fmt.Sprint(j["output"]), "CF_NODE_OK") {
		return errors.New("reconnected job did not complete")
	}
	pass("gateway process reconnect preserves the node job and its successful result")
	duplicate, e := call("exec", args)
	if e != nil {
		return e
	}
	if duplicate["job_id"] != id {
		return errors.New("same operation created another job")
	}
	v, e = call("read", map[string]any{"work_id": work, "path": "executions.txt"})
	if e != nil {
		return e
	}
	if v["content"] != "once" {
		return errors.New("execution evidence is not exactly once")
	}
	pass("same operation ID returns the original job; disk marker remains exactly once")
	if _, e = call("checkpoint", map[string]any{"work_id": work, "operation_id": "cf-029-checkpoint", "summary": "Actual CF HTTPS node: exit1, exact edit, exit0, gateway reconnect, same job, one marker", "next_step": "acceptance complete", "evidence": []string{id}}); e != nil {
		return e
	}
	v, e = call("workspace_open", map[string]any{"work_id": work})
	if e != nil {
		return e
	}
	if len(v["checkpoints"].([]any)) != 1 {
		return errors.New("checkpoint not recovered")
	}
	pass("checkpoint and pinned work survive reconnection")
	return nil
}
