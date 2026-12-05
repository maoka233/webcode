package transport

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"sort"

	"webcode/internal/node"
)

// Keep the recovery rule within the first 512 characters of MCP instructions.
const RecoveryInstructions = "For remote coding, stay on the selected WB execution channel. Missing write tools do not prove earlier work failed. Before reporting blocked, use read-only context query=work:<work_id> or operation:<operation_id>, then job_read. Keep original IDs and per-reader cursors; never replay unknown effects. Verify job exit codes plus deployment evidence. Server tool inventory is not client visibility. Do not infer hidden agents or bypass permissions. "

type toolSurface struct {
	Name        string `json:"name"`
	ReadOnly    bool   `json:"read_only"`
	Destructive bool   `json:"destructive"`
	OpenWorld   bool   `json:"open_world"`
	Idempotent  bool   `json:"idempotent"`
}

type toolCatalog struct{ tools []toolSurface }

func (c *toolCatalog) register(name string, readOnly, destructive, openWorld bool) {
	c.tools = append(c.tools, toolSurface{name, readOnly, destructive, openWorld, !readOnly})
}

func (c *toolCatalog) result() node.Result {
	tools := append([]toolSurface(nil), c.tools...)
	sort.Slice(tools, func(i, j int) bool { return tools[i].Name < tools[j].Name })
	b, _ := json.Marshal(tools)
	h := sha256.Sum256(b)
	readOnly := 0
	for _, t := range tools {
		if t.ReadOnly {
			readOnly++
		}
	}
	return node.Result{
		"source":            "server_registered",
		"tools":             tools,
		"count":             len(tools),
		"read_only_count":   readOnly,
		"toolset_sha256":    hex.EncodeToString(h[:]),
		"fingerprint_scope": "tool names and safety annotations; not descriptions or input schemas",
		"client_visibility": "unknown; server inventory does not establish client tool availability",
	}
}

// Inspect identity fields only. Never marshal/log tool arguments containing
// commands, file content, stdin, credentials, or desktop input text.
func inputIdentity(in any) node.Result {
	r := node.Result{}
	v := reflect.ValueOf(in)
	if v.Kind() == reflect.Pointer && !v.IsNil() {
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return r
	}
	for field, key := range map[string]string{"WorkID": "work_id", "OperationID": "operation_id", "JobID": "job_id"} {
		f := v.FieldByName(field)
		if f.IsValid() && f.Kind() == reflect.String && f.String() != "" {
			s := f.String()
			if len(s) > 512 {
				s = s[:512]
			}
			r[key] = s
		}
	}
	return r
}

func finishIdentity(ids node.Result, out node.Result) {
	for _, key := range []string{"work_id", "operation_id", "job_id"} {
		if _, exists := ids[key]; !exists {
			if s, ok := out[key].(string); ok && s != "" {
				ids[key] = s
			}
		}
	}
	if _, exists := ids["work_id"]; !exists {
		switch w := out["work"].(type) {
		case node.Work:
			ids["work_id"] = w.ID
		case map[string]any:
			if s, ok := w["work_id"].(string); ok {
				ids["work_id"] = s
			}
		}
	}
}

func callTrace(requestID, tool string, ids node.Result) node.Result {
	r := node.Result{"request_id": requestID, "tool": tool, "source": "server_observed", "client_receipt": "unconfirmed; returning a response does not prove model or UI delivery"}
	for k, v := range ids {
		r[k] = v
	}
	return r
}

func freshRequestID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}
