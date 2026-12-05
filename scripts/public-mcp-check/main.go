// public-mcp-check verifies an explicitly selected owner URL using the official
// MCP SDK and the default Go HTTP client identity. It sends no OAuth credentials.
// File/command tests are confined to its own new fixture directory; remote job
// records are retained as evidence. Unknown command outcomes retain the fixture.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type options struct{ URLFile, Host, Instance, Version, Work, Parent, Report string }
type check struct {
	Name   string `json:"name"`
	Passed bool   `json:"passed"`
}
type report struct {
	Status            string  `json:"status"`
	Observed          string  `json:"observed_at"`
	Scope             string  `json:"scope"`
	Host              string  `json:"host"`
	Checks            []check `json:"checks"`
	WorkID            string  `json:"work_id,omitempty"`
	JobID             string  `json:"job_id,omitempty"`
	OperationID       string  `json:"operation_id,omitempty"`
	OriginRequestID   string  `json:"origin_request_id,omitempty"`
	FixtureCleaned    bool    `json:"fixture_cleaned"`
	RequestCount      int     `json:"request_count"`
	AuthHeaders       int     `json:"authorization_headers_sent"`
	CookieHeaders     int     `json:"cookie_headers_sent"`
	UserAgentOverride bool    `json:"user_agent_override"`
	Error             string  `json:"error,omitempty"`
}
type observedTransport struct {
	base                     http.RoundTripper
	mu                       sync.Mutex
	count, auth, cookies, ua int
}

func (t *observedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	t.mu.Lock()
	t.count++
	if r.Header.Get("Authorization") != "" {
		t.auth++
	}
	if r.Header.Get("Cookie") != "" {
		t.cookies++
	}
	if r.Header.Get("User-Agent") != "" {
		t.ua++
	}
	t.mu.Unlock()
	res, err := t.base.RoundTrip(r)
	if err != nil {
		return nil, fmt.Errorf("public request transport failed (%T)", err)
	}
	return res, nil
}
func (r *report) require(name string, ok bool) error {
	r.Checks = append(r.Checks, check{name, ok})
	if !ok {
		return errors.New(name)
	}
	return nil
}
func tool(ctx context.Context, s *mcp.ClientSession, name string, args any) (map[string]any, error) {
	result, err := s.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return nil, fmt.Errorf("%s protocol call failed: %w", name, err)
	}
	if result.IsError {
		return nil, fmt.Errorf("%s returned a tool error; inspect retained work/operation", name)
	}
	data, err := json.Marshal(result.StructuredContent)
	if err != nil {
		return nil, err
	}
	if string(data) == "null" {
		for _, c := range result.Content {
			if text, ok := c.(*mcp.TextContent); ok {
				data = []byte(text.Text)
				break
			}
		}
	}
	var out map[string]any
	if err = json.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	return out, nil
}
func str(m map[string]any, k string) string { s, _ := m[k].(string); return s }
func token() string {
	var b [12]byte
	if _, e := rand.Read(b[:]); e != nil {
		panic(e)
	}
	return hex.EncodeToString(b[:])
}
func loadEndpoint(o options) (string, error) {
	if !filepath.IsAbs(o.URLFile) || !filepath.IsAbs(o.Report) || !filepath.IsAbs(o.Parent) {
		return "", errors.New("absolute URL-file, report and fixture-parent paths required")
	}
	st, err := os.Lstat(o.URLFile)
	if err != nil {
		return "", errors.New("cannot inspect owner URL file")
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 || st.Size() > 2048 {
		return "", errors.New("owner URL must be in a private bounded regular file")
	}
	b, err := os.ReadFile(o.URLFile)
	if err != nil {
		return "", errors.New("cannot read owner URL file")
	}
	raw := strings.TrimSpace(string(b))
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host != o.Host || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.RawPath != "" {
		return "", errors.New("unexpected owner URL shape or host")
	}
	parts := strings.Split(u.Path, "/")
	if len(parts) != 4 || parts[1] != "direct" || parts[3] != "mcp" || len(parts[2]) != 64 {
		return "", errors.New("expected exact owner-link MCP path")
	}
	if _, err = hex.DecodeString(parts[2]); err != nil {
		return "", errors.New("invalid URL credential shape")
	}
	return raw, nil
}
func run(ctx context.Context, o options, r *report) error {
	endpoint, err := loadEndpoint(o)
	if err != nil {
		return err
	}
	tr := &observedTransport{base: http.DefaultTransport}
	client := &http.Client{Transport: tr, Timeout: 25 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("verification refuses redirects") }}
	defer func() {
		tr.mu.Lock()
		defer tr.mu.Unlock()
		r.RequestCount = tr.count
		r.AuthHeaders = tr.auth
		r.CookieHeaders = tr.cookies
		r.UserAgentOverride = tr.ua > 0
	}()
	sdk := mcp.NewClient(&mcp.Implementation{Name: "webcode-public-acceptance", Version: "1"}, nil)
	s, err := sdk.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: client, DisableStandaloneSSE: true, MaxRetries: -1}, nil)
	if err != nil {
		return errors.New("default SDK initialization failed; endpoint credential omitted")
	}
	defer s.Close()
	if err = r.require("default_sdk_initialize_without_oauth", true); err != nil {
		return err
	}
	tools, err := s.ListTools(ctx, nil)
	if err != nil {
		return err
	}
	names := []string{}
	for _, t := range tools.Tools {
		names = append(names, t.Name)
	}
	sort.Strings(names)
	want := []string{"checkpoint", "computer_act", "computer_observe", "context", "edit", "exec", "job_cancel", "job_input", "job_read", "read", "search", "workspace_open", "write"}
	if err = r.require("all_13_tool_names", strings.Join(names, ",") == strings.Join(want, ",")); err != nil {
		return err
	}
	state, err := tool(ctx, s, "context", map[string]any{})
	if err != nil {
		return err
	}
	if err = r.require("expected_live_node_and_version", str(state, "instance_id") == o.Instance && str(state, "version") == o.Version && str(state, "root") == o.Parent); err != nil {
		return err
	}
	read, err := tool(ctx, s, "read", map[string]any{"work_id": o.Work, "path": "AGENTS.md"})
	if err != nil {
		return err
	}
	if err = r.require("existing_work_read", len(str(read, "sha256")) == 64 && len(str(read, "content")) > 0); err != nil {
		return err
	}
	fixture, err := os.MkdirTemp(o.Parent, ".webcode-public-check-")
	if err != nil {
		return err
	}
	cleanupSafe := true
	defer func() {
		if cleanupSafe {
			if os.RemoveAll(fixture) == nil {
				r.FixtureCleaned = true
			}
		}
	}()
	prefix := "public-check-" + token()
	w, err := tool(ctx, s, "workspace_open", map[string]any{"path": fixture, "goal": "Owned temporary public MCP acceptance fixture", "operation_id": prefix + "-open"})
	if err != nil {
		return err
	}
	work, ok := w["work"].(map[string]any)
	if !ok {
		return errors.New("missing fixture work")
	}
	r.WorkID = str(work, "work_id")
	_, err = tool(ctx, s, "write", map[string]any{"work_id": r.WorkID, "operation_id": prefix + "-write", "path": "proof.txt", "content": "one"})
	if err != nil {
		return err
	}
	f, err := tool(ctx, s, "read", map[string]any{"work_id": r.WorkID, "path": "proof.txt"})
	if err != nil {
		return err
	}
	_, err = tool(ctx, s, "edit", map[string]any{"work_id": r.WorkID, "operation_id": prefix + "-edit", "path": "proof.txt", "expected_sha256": f["sha256"], "old": "one", "new": "two"})
	if err != nil {
		return err
	}
	if err = r.require("public_write_read_sha_edit", true); err != nil {
		return err
	}
	r.OperationID = prefix + "-exec"
	args := map[string]any{"work_id": r.WorkID, "operation_id": r.OperationID, "command": "set -eu; test \"$(cat proof.txt)\" = two; printf 'one\\n' >> run-once.txt; printf 'DIRECT_PUBLIC_OK\\n'", "wait_ms": 5000, "timeout_ms": 15000}
	cleanupSafe = false
	job, err := tool(ctx, s, "exec", args)
	if err != nil {
		return err
	}
	r.JobID = str(job, "job_id")
	for job["state"] == "running" || job["state"] == "queued" {
		job, err = tool(ctx, s, "job_read", map[string]any{"work_id": r.WorkID, "job_id": r.JobID, "cursor": 0, "wait_ms": 10000, "wait_mode": "completion"})
		if err != nil {
			return err
		}
	}
	switch job["state"] {
	case "succeeded", "failed", "cancelled", "timed_out":
		cleanupSafe = true
	}
	if err = r.require("public_exec_exit_zero", job["successful"] == true && job["exit_code"] == float64(0) && str(job, "output") == "DIRECT_PUBLIC_OK\n"); err != nil {
		return err
	}
	r.OriginRequestID = str(job, "origin_request_id")
	replay, err := tool(ctx, s, "exec", args)
	if err != nil {
		return err
	}
	marker, err := tool(ctx, s, "read", map[string]any{"work_id": r.WorkID, "path": "run-once.txt"})
	if err != nil {
		return err
	}
	if err = r.require("same_operation_not_executed_twice", replay["job_id"] == r.JobID && str(marker, "content") == "one\n" && str(replay, "origin_request_id") == r.OriginRequestID); err != nil {
		return err
	}
	recovered, err := tool(ctx, s, "context", map[string]any{"query": "operation:" + r.OperationID})
	if err != nil {
		return err
	}
	op, _ := recovered["selected_operation"].(map[string]any)
	if err = r.require("readonly_receipt_recovery", op["job_id"] == r.JobID && recovered["read_only_recovery"] == true); err != nil {
		return err
	}
	negative := func(path string, expected int, challenge bool) error {
		req, e := http.NewRequestWithContext(ctx, "POST", "https://"+o.Host+path, strings.NewReader(`{}`))
		if e != nil {
			return e
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		res, e := client.Do(req)
		if e != nil {
			return e
		}
		defer res.Body.Close()
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 65536))
		if res.StatusCode != expected || (res.Header.Get("WWW-Authenticate") != "") != challenge {
			return fmt.Errorf("negative check expected %d received %d", expected, res.StatusCode)
		}
		return nil
	}
	wrong := strings.Repeat("0", 64)
	if strings.Contains(endpoint, wrong) {
		wrong = strings.Repeat("1", 64)
	}
	if err = negative("/direct/"+wrong+"/mcp", 404, false); err != nil {
		return err
	}
	if err = r.require("wrong_direct_credential_404", true); err != nil {
		return err
	}
	if err = negative("/mcp", 401, true); err != nil {
		return err
	}
	if err = r.require("original_oauth_still_required", true); err != nil {
		return err
	}
	tr.mu.Lock()
	noAuth := tr.auth == 0 && tr.cookies == 0 && tr.ua == 0
	tr.mu.Unlock()
	return r.require("no_auth_cookies_or_custom_user_agent", noAuth)
}
func main() {
	var o options
	flag.StringVar(&o.URLFile, "url-file", "", "private owner URL file")
	flag.StringVar(&o.Host, "host", "", "expected public host")
	flag.StringVar(&o.Instance, "instance", "", "expected persisted node instance")
	flag.StringVar(&o.Version, "version", "", "expected live version")
	flag.StringVar(&o.Work, "existing-work", "", "existing work for read-only check")
	flag.StringVar(&o.Parent, "fixture-parent", "", "explicit parent for owned temporary fixture")
	flag.StringVar(&o.Report, "report", "", "NEW private report path")
	flag.Parse()
	if _, err := os.Lstat(o.Report); !os.IsNotExist(err) {
		fmt.Fprintln(os.Stderr, "report path must not already exist")
		os.Exit(2)
	}
	r := &report{Status: "running", Observed: time.Now().UTC().Format(time.RFC3339), Scope: "real public HTTPS with official MCP SDK; not ChatGPT connector-install acceptance", Host: o.Host, Checks: []check{}}
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	err := run(ctx, o, r)
	if err != nil {
		r.Status = "failed"
		r.Error = err.Error()
		if b, e := os.ReadFile(o.URLFile); e == nil {
			raw := strings.TrimSpace(string(b))
			r.Error = strings.ReplaceAll(r.Error, raw, "[owner-url-redacted]")
			if u, e := url.Parse(raw); e == nil {
				for _, part := range strings.Split(u.Path, "/") {
					if len(part) == 64 {
						r.Error = strings.ReplaceAll(r.Error, part, "[credential-redacted]")
					}
				}
			}
		}
	} else {
		r.Status = "passed"
	}
	b, _ := json.MarshalIndent(r, "", "  ")
	b = append(b, '\n')
	f, e := os.OpenFile(o.Report, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		fmt.Fprintln(os.Stderr, "cannot write verification report")
		os.Exit(2)
	}
	_, e = f.Write(b)
	closeErr := f.Close()
	if e != nil || closeErr != nil {
		fmt.Fprintln(os.Stderr, "cannot finish verification report")
		os.Exit(2)
	}
	os.Stdout.Write(b)
	if err != nil {
		os.Exit(1)
	}
}
