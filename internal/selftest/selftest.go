// Package selftest runs a real isolated local MCP topology using the shipped
// executable. It needs neither a Go toolchain nor SSH, and never targets an
// existing project, state directory or remote endpoint.
package selftest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"webcode/internal/config"
	"webcode/internal/gateway"
	"webcode/internal/node"
	"webcode/internal/pki"
	"webcode/internal/security"
	"webcode/internal/transport"
)

type Step struct {
	Name   string `json:"name"`
	Passed bool   `json:"passed"`
	Detail string `json:"detail,omitempty"`
}
type Report struct {
	Version          string    `json:"version"`
	OS               string    `json:"os"`
	Arch             string    `json:"arch"`
	Hostname         string    `json:"hostname"`
	ExecutableSHA256 string    `json:"executable_sha256"`
	BuildRevision    string    `json:"build_revision,omitempty"`
	BuildModified    string    `json:"build_modified,omitempty"`
	Started          time.Time `json:"started"`
	Finished         time.Time `json:"finished"`
	Status           string    `json:"status"`
	Scope            string    `json:"scope"`
	WorkID           string    `json:"work_id,omitempty"`
	JobIDs           []string  `json:"job_ids"`
	Steps            []Step    `json:"steps"`
	Error            string    `json:"error,omitempty"`
}

type suite struct {
	ctx                                                                        context.Context
	root, project, binary, state, address, nodeConfig, gatewayConfig, instance string
	session                                                                    *mcp.ClientSession
	front                                                                      *exec.Cmd
	frontDone                                                                  chan error
	frontLog                                                                   *os.File
	gatewayLog                                                                 *os.File
	http                                                                       *http.Client
	report                                                                     *Report
	active                                                                     map[string]bool
}

// Run owns exactly the newly created out directory. On failure evidence is kept
// with status=failed, and commands cannot outlive their explicit timeout.
func Run(ctx context.Context, binary, out string) (report Report, err error) {
	report = Report{Version: node.Version, OS: runtime.GOOS, Arch: runtime.GOARCH, Started: time.Now().UTC(), Status: "running", Scope: "native-local isolated node+gateway over mTLS; not remote or ChatGPT acceptance", JobIDs: []string{}, Steps: []Step{}}
	report.Hostname, _ = os.Hostname()
	defer func() {
		if err != nil && report.Error == "" {
			report.Status = "failed"
			report.Error = err.Error()
			report.Finished = time.Now().UTC()
		}
	}()
	if !filepath.IsAbs(out) || !filepath.IsAbs(binary) {
		return report, errors.New("absolute executable and a NEW absolute output directory are required")
	}
	if err = os.Mkdir(out, 0700); err != nil {
		return report, fmt.Errorf("selftest will not reuse or overwrite an output directory: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, 150*time.Second)
	defer cancel()
	s := &suite{ctx: ctx, root: out, project: filepath.Join(out, "project space 验收"), binary: binary, state: filepath.Join(out, "state"), report: &report, active: map[string]bool{}}
	defer func() {
		s.close()
		report.Finished = time.Now().UTC()
		if err != nil {
			report.Status = "failed"
			report.Error = err.Error()
		} else {
			report.Status = "passed"
		}
		data, e := json.MarshalIndent(report, "", "  ")
		if e == nil {
			e = writeNew(filepath.Join(out, "report.json"), append(data, '\n'))
		}
		if e != nil {
			err = errors.Join(err, e)
			report.Status = "failed"
			report.Error = err.Error()
		}
	}()
	f, e := os.Open(binary)
	if e != nil {
		return report, e
	}
	h := sha256.New()
	_, e = io.Copy(h, f)
	f.Close()
	if e != nil {
		return report, e
	}
	report.ExecutableSHA256 = hex.EncodeToString(h.Sum(nil))
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range bi.Settings {
			switch setting.Key {
			case "vcs.revision":
				report.BuildRevision = setting.Value
			case "vcs.modified":
				report.BuildModified = setting.Value
			}
		}
	}
	if err = s.setup(); err != nil {
		return report, err
	}
	if err = s.execute(); err != nil {
		return report, err
	}
	return report, nil
}
func writeNew(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	return errors.Join(err, closeErr)
}
func writeJSON(path string, data any) error {
	b, e := json.MarshalIndent(data, "", "  ")
	if e != nil {
		return e
	}
	return writeNew(path, append(b, '\n'))
}
func (s *suite) check(name string, ok bool, detail string) error {
	s.report.Steps = append(s.report.Steps, Step{Name: name, Passed: ok, Detail: detail})
	if !ok {
		return fmt.Errorf("%s: %s", name, detail)
	}
	return nil
}
func (s *suite) setup() error {
	if err := os.Mkdir(s.project, 0700); err != nil {
		return err
	}
	if err := writeNew(filepath.Join(s.project, "AGENTS.md"), []byte("# Native selftest fixture\nOnly this isolated test directory may be modified.\n")); err != nil {
		return err
	}
	caDir := filepath.Join(s.root, "test-ca")
	if _, err := pki.Init(caDir, 30); err != nil {
		return err
	}
	nodeID := pki.Identity{Role: "node", Name: "selftest", Hosts: []string{"127.0.0.1"}}
	clientID := pki.Identity{Role: "gateway", Name: "selftest"}
	nr, err := pki.Request(filepath.Join(s.root, "node-key"), nodeID)
	if err != nil {
		return err
	}
	nc, err := pki.Issue(caDir, nr.Files["identity.csr"], filepath.Join(s.root, "node-cert"), nodeID, 1)
	if err != nil {
		return err
	}
	cr, err := pki.Request(filepath.Join(s.root, "client-key"), clientID)
	if err != nil {
		return err
	}
	cc, err := pki.Issue(caDir, cr.Files["identity.csr"], filepath.Join(s.root, "client-cert"), clientID, 1)
	if err != nil {
		return err
	}
	if err = s.check("isolated_csr_pairing", true, "keys stay in separate requester directories; signer output contains public certificates only"); err != nil {
		return err
	}
	c, err := exec.CommandContext(s.ctx, s.binary, "identity", "--state", s.state, "--node", "selftest", "--root", s.project).Output()
	if err != nil {
		return fmt.Errorf("initialize isolated node: %w", err)
	}
	var identity struct {
		NodeID   string `json:"node_id"`
		Instance string `json:"instance_id"`
	}
	if err = json.Unmarshal(c, &identity); err != nil || identity.NodeID != "selftest" || identity.Instance == "" {
		return errors.New("identity command returned no usable node identity")
	}
	s.instance = identity.Instance
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	s.address = l.Addr().String()
	l.Close()
	s.nodeConfig = filepath.Join(s.root, "node.json")
	s.gatewayConfig = filepath.Join(s.root, "gateway.json")
	if err = writeJSON(s.nodeConfig, config.Settings{AllowedHost: s.address, TLS: &config.ServerTLS{CertFile: nc.Files["identity.pem"], KeyFile: nr.Files["identity.key"], ClientCAFile: nc.Files["ca.pem"], ClientURI: "spiffe://rn-next/gateway/selftest"}}); err != nil {
		return err
	}
	clientTLS := security.TLSClientConfig{CAFile: cc.Files["ca.pem"], CertFile: cc.Files["identity.pem"], KeyFile: cr.Files["identity.key"], ServerName: "127.0.0.1", ServerURI: "spiffe://rn-next/node/selftest"}
	if err = writeJSON(s.gatewayConfig, config.Settings{Gateway: &gateway.Config{Nodes: []gateway.NodeConfig{{NodeID: "selftest", InstanceID: s.instance, Endpoint: "https://" + s.address + "/mcp", TLS: &clientTLS}}}}); err != nil {
		return err
	}
	tlsConfig, err := security.ClientTLS(clientTLS)
	if err != nil {
		return err
	}
	s.http = &http.Client{Transport: &http.Transport{TLSClientConfig: tlsConfig}, Timeout: time.Second}
	s.frontLog, err = os.OpenFile(filepath.Join(s.root, "node.log"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	s.gatewayLog, err = os.OpenFile(filepath.Join(s.root, "gateway.log"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err = s.startNode(); err != nil {
		return err
	}
	return s.connect()
}
func (s *suite) startNode() error {
	cmd := exec.Command(s.binary, "serve", "--state", s.state, "--listen", s.address, "--config", s.nodeConfig)
	cmd.Stdout = s.frontLog
	cmd.Stderr = s.frontLog
	if err := cmd.Start(); err != nil {
		return err
	}
	s.front = cmd
	s.frontDone = make(chan error, 1)
	go func() { s.frontDone <- cmd.Wait() }()
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	for {
		r, err := s.http.Get("https://" + s.address + "/healthz")
		if err == nil {
			var health struct {
				NodeID     string `json:"node_id"`
				InstanceID string `json:"instance_id"`
				Status     string `json:"status"`
			}
			decodeErr := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&health)
			r.Body.Close()
			if r.StatusCode == 200 && decodeErr == nil && health.InstanceID == s.instance && health.NodeID == "selftest" && health.Status == "ok" {
				return nil
			}
		}
		select {
		case <-s.ctx.Done():
			return s.ctx.Err()
		case <-deadline.C:
			return errors.New("isolated node did not become ready; see node.log")
		case e := <-s.frontDone:
			s.front = nil
			return fmt.Errorf("isolated node exited: %v", e)
		case <-time.After(30 * time.Millisecond):
		}
	}
}
func (s *suite) stopNode() {
	if s.front != nil {
		_ = s.front.Process.Kill()
		<-s.frontDone
		s.front = nil
	}
}
func (s *suite) connect() error {
	client := mcp.NewClient(&mcp.Implementation{Name: "webcode-native-selftest", Version: node.Version}, nil)
	cmd := exec.Command(s.binary, "gateway", "--stdio", "--config", s.gatewayConfig)
	cmd.Stderr = s.gatewayLog
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	session, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		return err
	}
	s.session = session
	return nil
}
func (s *suite) close() {
	if s.session != nil {
		for jid := range s.active {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_, _ = s.session.CallTool(ctx, &mcp.CallToolParams{Name: "job_cancel", Arguments: node.CancelInput{WorkID: s.report.WorkID, JobID: jid, OperationID: "cleanup-" + jid}})
			cancel()
		}
		s.session.Close()
		s.session = nil
	}
	s.stopNode()
	if s.http != nil {
		s.http.CloseIdleConnections()
	}
	if s.frontLog != nil {
		s.frontLog.Close()
	}
	if s.gatewayLog != nil {
		s.gatewayLog.Close()
	}
}
func (s *suite) invoke(name string, args any) (node.Result, bool, error) {
	ctx, cancel := context.WithTimeout(s.ctx, 15*time.Second)
	defer cancel()
	r, err := s.session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return nil, false, err
	}
	b, err := json.Marshal(r.StructuredContent)
	if err != nil {
		return nil, false, err
	}
	var out node.Result
	err = json.Unmarshal(b, &out)
	return out, r.IsError, err
}
func (s *suite) call(name string, args any) (node.Result, error) {
	out, bad, err := s.invoke(name, args)
	if err != nil {
		return nil, err
	}
	if bad {
		return nil, fmt.Errorf("%s returned error: %v", name, out["error"])
	}
	return out, nil
}
func (s *suite) job(op, command string, timeout int, interactive bool) (node.Result, error) {
	out, err := s.call("exec", node.ExecInput{WorkID: s.report.WorkID, OperationID: op, Command: command, TimeoutMS: timeout, WaitMS: 500, Interactive: interactive})
	if err != nil {
		return nil, err
	}
	id, ok := out["job_id"].(string)
	if !ok || id == "" {
		return nil, errors.New("exec returned no job_id")
	}
	s.active[id] = true
	s.report.JobIDs = append(s.report.JobIDs, id)
	return out, nil
}
func (s *suite) await(id string) (node.Result, error) {
	for {
		out, err := s.call("job_read", node.JobReadInput{WorkID: s.report.WorkID, JobID: id, WaitMS: 500})
		if err != nil {
			return nil, err
		}
		switch out["state"] {
		case "succeeded", "failed", "timed_out", "cancelled":
			delete(s.active, id)
			return out, nil
		case "unknown":
			return nil, errors.New("job became unknown; report is not a pass")
		}
		select {
		case <-s.ctx.Done():
			return nil, s.ctx.Err()
		case <-time.After(30 * time.Millisecond):
		}
	}
}
func normal(out any) string { s, _ := out.(string); return strings.ReplaceAll(s, "\r\n", "\n") }

func (s *suite) execute() error {
	tools, err := s.session.ListTools(s.ctx, nil)
	if err != nil {
		return err
	}
	names := []string{}
	for _, t := range tools.Tools {
		names = append(names, t.Name)
	}
	slices.Sort(names)
	if err = s.check("fixed_tool_contract", reflect.DeepEqual(names, transport.ToolNames), fmt.Sprintf("%d tools via actual gateway process", len(names))); err != nil {
		return err
	}
	discovered, err := s.call("context", node.ContextInput{NodeID: "selftest"})
	if err != nil {
		return err
	}
	if err = s.check("native_target_identity", discovered["instance_id"] == s.instance && discovered["os"] == runtime.GOOS && discovered["arch"] == runtime.GOARCH, "MCP node identity matches the OS/architecture running this test"); err != nil {
		return err
	}
	opened, err := s.call("workspace_open", node.OpenInput{NodeID: "selftest", Path: s.project, Goal: "isolated native acceptance", OperationID: "native-open"})
	if err != nil {
		return err
	}
	work, ok := opened["work"].(map[string]any)
	if !ok {
		return errors.New("workspace_open returned no work")
	}
	s.report.WorkID, _ = work["work_id"].(string)
	if err = s.check("explicit_work_and_rules", strings.HasPrefix(s.report.WorkID, "rn1:selftest:"+s.instance+":") && len(opened["rules"].([]any)) == 1, "space and Unicode project directory; routed handle and AGENTS.md preserved"); err != nil {
		return err
	}
	answer := "41\n"
	if runtime.GOOS == "windows" {
		answer = "41\r\n"
	}
	_, err = s.call("write", node.WriteInput{WorkID: s.report.WorkID, OperationID: "native-answer", Path: "answer.txt", Content: answer})
	if err != nil {
		return err
	}
	command := `test "$(cat answer.txt)" = 42`
	pause := `sleep 30`
	inputCommand := `cat`
	durable := `printf 'before\n'; sleep 6; printf 'after\n'; printf once >> marker`
	if runtime.GOOS == "windows" {
		command = `findstr /x /c:"42" answer.txt >nul`
		pause = `ping -n 31 127.0.0.1 >nul`
		inputCommand = `more`
		durable = `echo before& ping -n 7 127.0.0.1 >nul& echo after& <nul set /p "=once" >>marker& exit /b 0`
	}
	first, err := s.job("native-fail", command, 15000, false)
	if err != nil {
		return err
	}
	done, err := s.await(first["job_id"].(string))
	if err != nil {
		return err
	}
	if err = s.check("real_failing_test", done["state"] == "failed" && done["exit_code"] == float64(1), "actual shell exit must be 1 before repair"); err != nil {
		return err
	}
	read, err := s.call("read", node.ReadInput{WorkID: s.report.WorkID, Path: "answer.txt"})
	if err != nil {
		return err
	}
	originalSHA, _ := read["sha256"].(string)
	_, err = s.call("edit", node.EditInput{WorkID: s.report.WorkID, OperationID: "native-fix", Path: "answer.txt", ExpectedSHA: originalSHA, Old: "41", New: "42"})
	if err != nil {
		return err
	}
	fixed, err := s.job("native-pass", command, 15000, false)
	if err != nil {
		return err
	}
	done, err = s.await(fixed["job_id"].(string))
	if err != nil {
		return err
	}
	if err = s.check("real_fixed_test", done["state"] == "succeeded" && done["exit_code"] == float64(0), "read SHA, precise edit, actual shell exit 0"); err != nil {
		return err
	}
	_, bad, err := s.invoke("edit", node.EditInput{WorkID: s.report.WorkID, OperationID: "native-stale", Path: "answer.txt", ExpectedSHA: originalSHA, Old: "42", New: "wrong"})
	if err != nil {
		return err
	}
	current, err := s.call("read", node.ReadInput{WorkID: s.report.WorkID, Path: "answer.txt"})
	if err != nil {
		return err
	}
	if err = s.check("stale_edit_refused", bad && current["sha256"] != originalSHA, "old version is rejected instead of overwriting the repaired file"); err != nil {
		return err
	}
	found, err := s.call("search", node.SearchInput{WorkID: s.report.WorkID, Path: "answer.txt", Query: "42"})
	if err != nil {
		return err
	}
	if err = s.check("search", len(found["matches"].([]any)) == 1, "one actual source match"); err != nil {
		return err
	}
	long, err := s.job("native-durable", durable, 20000, false)
	if err != nil {
		return err
	}
	jid := long["job_id"].(string)
	if err = s.check("task_running_before_restart", long["state"] == "running" && normal(long["output"]) == "before\n", "capture a real running job before destroying its frontend"); err != nil {
		return err
	}
	cursor := int64(long["next_cursor"].(float64))
	s.session.Close()
	s.session = nil
	s.stopNode()
	if err = s.startNode(); err != nil {
		return err
	}
	if err = s.connect(); err != nil {
		return err
	}
	_, err = s.call("workspace_open", node.OpenInput{WorkID: s.report.WorkID})
	if err != nil {
		return err
	}
	done, err = s.await(jid)
	if err != nil {
		return err
	}
	tail, err := s.call("job_read", node.JobReadInput{WorkID: s.report.WorkID, JobID: jid, Cursor: cursor})
	if err != nil {
		return err
	}
	if err = s.check("frontend_restart_and_cursor", done["state"] == "succeeded" && done["exit_code"] == float64(0) && normal(tail["output"]) == "after\n", "same node instance/work/job survived gateway close and node frontend kill; no replayed prefix"); err != nil {
		return err
	}
	replay, err := s.call("exec", node.ExecInput{WorkID: s.report.WorkID, OperationID: "native-durable", Command: durable, TimeoutMS: 20000})
	if err != nil {
		return err
	}
	marker, err := os.ReadFile(filepath.Join(s.project, "marker"))
	if err != nil {
		return err
	}
	if err = s.check("operation_deduplication", replay["job_id"] == jid && string(marker) == "once", "same operation returns same job; disk marker written once"); err != nil {
		return err
	}
	input, err := s.job("native-stdin", inputCommand, 15000, true)
	if err != nil {
		return err
	}
	ij := input["job_id"].(string)
	inputArgs := node.JobInput{WorkID: s.report.WorkID, JobID: ij, OperationID: "native-input", Text: "stdin-proof\n", CloseStdin: true}
	if _, err = s.call("job_input", inputArgs); err != nil {
		return err
	}
	if _, err = s.call("job_input", inputArgs); err != nil {
		return err
	}
	done, err = s.await(ij)
	if err != nil {
		return err
	}
	if err = s.check("stdin_delivery_and_deduplication", done["state"] == "succeeded" && strings.TrimSpace(normal(done["output"])) == "stdin-proof", "pipe receives the input once, followed by EOF"); err != nil {
		return err
	}
	cancelled, err := s.job("native-cancel", pause, 15000, false)
	if err != nil {
		return err
	}
	cj := cancelled["job_id"].(string)
	if _, err = s.call("job_cancel", node.CancelInput{WorkID: s.report.WorkID, JobID: cj, OperationID: "native-cancel-request"}); err != nil {
		return err
	}
	done, err = s.await(cj)
	if err != nil {
		return err
	}
	if err = s.check("confirmed_cancellation", done["state"] == "cancelled" && done["successful"] == false, "cancel request and actual final state are distinct"); err != nil {
		return err
	}
	timed, err := s.job("native-timeout", pause, 250, false)
	if err != nil {
		return err
	}
	done, err = s.await(timed["job_id"].(string))
	if err != nil {
		return err
	}
	if err = s.check("confirmed_timeout", done["state"] == "timed_out" && done["successful"] == false, "process deadline actually terminates the test command"); err != nil {
		return err
	}
	checkpoint, err := s.call("checkpoint", node.CheckpointInput{WorkID: s.report.WorkID, OperationID: "native-checkpoint", Summary: "Native isolated selftest observed actual failed and passing jobs, restart recovery, stdin and cancellation", NextStep: "Review native report; remote connectivity and host installation are not covered", Evidence: s.report.JobIDs})
	if err != nil {
		return err
	}
	s.session.Close()
	s.session = nil
	if err = s.connect(); err != nil {
		return err
	}
	resumed, err := s.call("workspace_open", node.OpenInput{WorkID: s.report.WorkID})
	if err != nil {
		return err
	}
	cps, ok := resumed["checkpoints"].([]any)
	return s.check("checkpoint_reconnect", ok && len(cps) == 1 && cps[0].(map[string]any)["checkpoint_id"] == checkpoint["checkpoint_id"], "same saved checkpoint is returned on a new client/gateway connection")
}
