package node

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"
	"webcode/internal/computer"
)

const Version = "0.2.11-dev"

type Result = map[string]any

type Fault struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
	Details   Result `json:"details,omitempty"`
}

func (f *Fault) Error() string        { return f.Code + ": " + f.Message }
func fail(code, message string) error { return &Fault{Code: code, Message: message} }
func ErrorResult(err error) Result {
	var f *Fault
	if !errors.As(err, &f) {
		f = &Fault{Code: "internal_error", Message: err.Error()}
	}
	return Result{"error": f}
}
func id(prefix string) string {
	b := make([]byte, 16)
	if _, e := rand.Read(b); e != nil {
		panic(e)
	}
	return prefix + hex.EncodeToString(b)
}
func digest(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }
func fingerprint(v any) string {
	b, e := json.Marshal(v)
	if e != nil {
		panic(e)
	}
	return digest(b)
}

var opPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)

func validOperation(s string) error {
	if !opPattern.MatchString(s) {
		return fail("invalid_operation_id", "operation_id must be 1-128 letters, digits, or . _ : -; reuse it only to retry the same operation")
	}
	return nil
}
func now() int64 { return time.Now().UnixMilli() }
func bounded(v, defaultValue, max int) int {
	if v <= 0 {
		return defaultValue
	}
	if v > max {
		return max
	}
	return v
}
func marshal(v any) string {
	b, e := json.Marshal(v)
	if e != nil {
		panic(e)
	}
	return string(b)
}
func requireLimit(s string, max int, name string) error {
	if len(s) > max {
		return fail("input_too_large", fmt.Sprintf("%s exceeds %d bytes", name, max))
	}
	return nil
}

type Config struct{ StateDir, NodeID, Root, Executable string }
type Work struct {
	ID          string `json:"work_id"`
	WorkspaceID string `json:"workspace_id"`
	NodeID      string `json:"node_id"`
	Path        string `json:"path"`
	Goal        string `json:"goal"`
	Created     int64  `json:"created_at_ms"`
}
type ContextInput struct {
	Detail string `json:"detail,omitempty" jsonschema:"compact by default; full includes historical tasks and debug metadata"`
	NodeID string `json:"node_id,omitempty" jsonschema:"Explicit node selector; at a gateway omission queries registered nodes"`
	Query  string `json:"query,omitempty" jsonschema:"Filter work goals or paths; no implicit current workspace"`
}
type OpenInput struct {
	Detail      string            `json:"detail,omitempty" jsonschema:"compact by default; full includes task and checkpoint history"`
	KnownRules  map[string]string `json:"known_rules,omitempty" jsonschema:"Previously received absolute rule paths to SHA256; only exact unchanged content may be omitted"`
	NodeID      string            `json:"node_id,omitempty" jsonschema:"Required to create work through a gateway; omit when resuming a routed work_id"`
	Path        string            `json:"path,omitempty" jsonschema:"Absolute existing directory when creating a work"`
	WorkID      string            `json:"work_id,omitempty" jsonschema:"Explicit persisted work to resume; omit path and goal when resuming"`
	Goal        string            `json:"goal,omitempty" jsonschema:"Concrete development goal for a new work"`
	OperationID string            `json:"operation_id,omitempty" jsonschema:"Required for a new work; stable retry identifier"`
}
type ReadInput struct {
	Files      []ReadRange       `json:"files,omitempty" jsonschema:"Batch of 1-16 text file ranges instead of path; max_bytes is the total content budget"`
	KnownRules map[string]string `json:"known_rules,omitempty" jsonschema:"Caller-known absolute rule paths to SHA256; changed rules are always included"`
	WorkID     string            `json:"work_id"`
	Path       string            `json:"path,omitempty" jsonschema:"Single file path relative to this work; omit when files is supplied"`
	StartLine  int               `json:"start_line,omitempty" jsonschema:"1-based starting line"`
	MaxLines   int               `json:"max_lines,omitempty" jsonschema:"Default 200; maximum 1000"`
	MaxBytes   int               `json:"max_bytes,omitempty" jsonschema:"Default 65536; maximum 262144"`
}
type WriteInput struct {
	LeaseWaitMS *int   `json:"lease_wait_ms,omitempty" jsonschema:"Bounded wait for a busy workspace before any write; default 1000ms, zero immediate, maximum 5000ms"`
	WorkID      string `json:"work_id"`
	OperationID string `json:"operation_id"`
	Path        string `json:"path"`
	Content     string `json:"content"`
	ExpectedSHA string `json:"expected_sha256,omitempty" jsonschema:"Required to overwrite an existing file; omit for create-only"`
}
type EditInput struct {
	Files           []FilePatch `json:"files,omitempty" jsonschema:"Batch of 1-16 existing files with exact text edits; all files are prechecked before any write; per-file atomic writes, not a filesystem-wide transaction"`
	LeaseWaitMS     *int        `json:"lease_wait_ms,omitempty" jsonschema:"Bounded wait before any edit; default 1000ms, zero immediate, maximum 5000ms"`
	WorkID          string      `json:"work_id"`
	OperationID     string      `json:"operation_id"`
	Path            string      `json:"path,omitempty"`
	ExpectedSHA     string      `json:"expected_sha256,omitempty" jsonschema:"Full file SHA-256 returned by read; single-file mode"`
	Old             string      `json:"old,omitempty" jsonschema:"Exact nonempty text to replace; single-file mode"`
	New             string      `json:"new,omitempty"`
	ExpectedMatches int         `json:"expected_matches,omitempty" jsonschema:"Default 1; mismatch fails without editing"`
}
type SearchInput struct {
	KnownRules    map[string]string `json:"known_rules,omitempty" jsonschema:"Caller-known rule hashes; exact unchanged content may be omitted"`
	WorkID        string            `json:"work_id"`
	Query         string            `json:"query"`
	Path          string            `json:"path,omitempty" jsonschema:"Subdirectory within the work; default dot"`
	Mode          string            `json:"mode,omitempty" jsonschema:"content (default) or files; files matches a path substring"`
	Regex         bool              `json:"regex,omitempty"`
	Limit         int               `json:"limit,omitempty" jsonschema:"Default 50; maximum 200; narrow query if truncated"`
	IncludeHidden bool              `json:"include_hidden,omitempty"`
}
type ExecInput struct {
	WaitMode    string `json:"wait_mode,omitempty" jsonschema:"auto/completion waits for command completion or budget; data returns on first output. Interactive prompts always return promptly"`
	LeaseWaitMS *int   `json:"lease_wait_ms,omitempty" jsonschema:"Wait for busy workspace before starting; default 1000ms, zero immediate, maximum 5000ms. Disconnection before admission starts no job"`
	WorkID      string `json:"work_id"`
	OperationID string `json:"operation_id" jsonschema:"Reuse on transport retries; new identifier for a genuinely new execution"`
	Command     string `json:"command" jsonschema:"Command for the selected shell; runs with node user's OS privileges"`
	Cwd         string `json:"cwd,omitempty" jsonschema:"Subdirectory relative to this work; default dot"`
	Shell       string `json:"shell,omitempty" jsonschema:"Executable path or name; default sh on Unix or cmd.exe on Windows"`
	TimeoutMS   int    `json:"timeout_ms,omitempty" jsonschema:"Command lifetime; default 600000; maximum 86400000"`
	WaitMS      int    `json:"wait_ms,omitempty" jsonschema:"Foreground response budget, default 1000ms, maximum 15000ms; never the command lifetime; interactive jobs return on first output"`
	Interactive bool   `json:"interactive,omitempty" jsonschema:"Keep a stdin pipe for job_input; not a PTY"`
}
type JobReadInput struct {
	WaitMode string `json:"wait_mode,omitempty" jsonschema:"auto (default) coalesces noninteractive output until completion or wait_ms; data returns first new output; interactive jobs always use data behavior"`
	WorkID   string `json:"work_id"`
	JobID    string `json:"job_id"`
	Cursor   int64  `json:"cursor,omitempty" jsonschema:"Byte offset returned by next_cursor; independent for every reader"`
	MaxBytes int    `json:"max_bytes,omitempty" jsonschema:"Default 65536; maximum 262144"`
	WaitMS   int    `json:"wait_ms,omitempty" jsonschema:"Response wait budget, maximum 15000ms; zero returns immediately; use next_action to avoid empty polling"`
}
type JobInput struct {
	WorkID      string `json:"work_id"`
	JobID       string `json:"job_id"`
	OperationID string `json:"operation_id"`
	Text        string `json:"text,omitempty"`
	CloseStdin  bool   `json:"close_stdin,omitempty"`
}
type CancelInput struct {
	WorkID      string `json:"work_id"`
	JobID       string `json:"job_id"`
	OperationID string `json:"operation_id"`
}

// Desktop inputs are versioned by their observation-based contract.
// The unsafe pre-release display-index coordinates are intentionally not accepted.
type ComputerObserveInput = computer.ObserveInput
type ComputerAction = computer.Action
type ComputerActInput = computer.ActInput
type CheckpointInput struct {
	WorkID      string   `json:"work_id"`
	OperationID string   `json:"operation_id"`
	Summary     string   `json:"summary" jsonschema:"Model-authored summary; not a substitute for execution evidence"`
	NextStep    string   `json:"next_step"`
	Evidence    []string `json:"evidence,omitempty" jsonschema:"Job IDs or file paths supporting the summary; assertions remain model-authored"`
}
