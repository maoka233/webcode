package node

import (
	"context"
	"fmt"
	"os"
	"strings"
	"unicode/utf8"
)

type ReadRange struct {
	Path      string `json:"path"`
	StartLine int    `json:"start_line,omitempty"`
	MaxLines  int    `json:"max_lines,omitempty"`
	MaxBytes  int    `json:"max_bytes,omitempty"`
}
type TextEdit struct {
	Old             string `json:"old"`
	New             string `json:"new"`
	ExpectedMatches int    `json:"expected_matches,omitempty"`
}
type FilePatch struct {
	Path        string     `json:"path"`
	ExpectedSHA string     `json:"expected_sha256"`
	Edits       []TextEdit `json:"edits"`
}

// Keep the exact v0.2.4 JSON field order and presence in persisted single-edit
// fingerprints, including new="" for deletions. New response/admission options
// must never turn a transport retry into a new mutation.
type legacyEditInput struct {
	WorkID          string `json:"work_id"`
	OperationID     string `json:"operation_id"`
	Path            string `json:"path"`
	ExpectedSHA     string `json:"expected_sha256"`
	Old             string `json:"old"`
	New             string `json:"new"`
	ExpectedMatches int    `json:"expected_matches,omitempty"`
}

func legacyEdit(in EditInput) legacyEditInput {
	return legacyEditInput{in.WorkID, in.OperationID, in.Path, in.ExpectedSHA, in.Old, in.New, in.ExpectedMatches}
}

func (n *Node) readMany(ctx context.Context, in ReadInput) (Result, error) {
	if len(in.Files) > 16 || in.Path != "" || in.StartLine != 0 || in.MaxLines != 0 {
		return nil, fail("invalid_batch_read", "use 1-16 files instead of path/start_line/max_lines; each range has its own options")
	}
	if _, err := n.Work(ctx, in.WorkID); err != nil {
		return nil, err
	}
	budget := bounded(in.MaxBytes, 65536, 262144)
	used := 0
	results := []Result{}
	rules := []Result{}
	seen := map[string]bool{}
	complete := true
	next := -1
	for i, f := range in.Files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if budget-used < 1 {
			next = i
			break
		}
		if f.Path == "" {
			return nil, fail("invalid_batch_read", "every file range needs a path")
		}
		max := bounded(f.MaxBytes, 16384, 262144)
		max = min(max, budget-used)
		r, err := n.readOne(ctx, ReadInput{WorkID: in.WorkID, Path: f.Path, StartLine: f.StartLine, MaxLines: f.MaxLines, MaxBytes: max})
		if err != nil {
			complete = false
			results = append(results, Result{"path": f.Path, "error": ErrorResult(err)["error"]})
			continue
		}
		if _, image := r["_image"]; image {
			complete = false
			results = append(results, Result{"path": f.Path, "error": &Fault{Code: "batch_text_only", Message: "Read an image with a single path request"}})
			continue
		}
		if rs, ok := r["rules"].([]Result); ok {
			for _, rule := range rs {
				p, _ := rule["path"].(string)
				if !seen[p] {
					seen[p] = true
					rules = append(rules, rule)
				}
			}
		}
		delete(r, "rules")
		delete(r, "work_id")
		if content, ok := r["content"].(string); ok {
			used += len(content)
		}
		if r["truncated"] == true {
			complete = false
		}
		results = append(results, r)
	}
	out := Result{"work_id": in.WorkID, "files": results, "rules": rules, "content_bytes": used, "content_budget": budget, "atomic_snapshot": false, "complete": complete && next < 0}
	if next >= 0 {
		out["next_index"] = next
		out["remaining_files"] = in.Files[next:]
		out["truncated"] = true
	}
	compactRules(out, in.KnownRules)
	return out, nil
}

type preparedFile struct {
	path   string
	before string
	after  []byte
	mode   os.FileMode
	edits  int
}

func patchText(data []byte, edits []TextEdit) ([]byte, error) {
	if !utf8.Valid(data) || strings.ContainsRune(string(data), 0) {
		return nil, fail("binary_file", "batch edit requires UTF-8 text")
	}
	text := string(data)
	for i, e := range edits {
		if e.Old == "" || !utf8.ValidString(e.Old) || !utf8.ValidString(e.New) || strings.ContainsRune(e.New, 0) {
			return nil, fail("invalid_edit", "nonempty UTF-8 old text and valid new text are required")
		}
		count := strings.Count(text, e.Old)
		expected := e.ExpectedMatches
		if expected <= 0 {
			expected = 1
		}
		if count != expected {
			return nil, fail("match_conflict", fmt.Sprintf("edit %d expected %d matches, got %d", i, expected, count))
		}
		size := int64(len(text)) + int64(count)*(int64(len(e.New))-int64(len(e.Old)))
		if size > maxFileBytes {
			return nil, fail("file_too_large", "edited file would exceed 8 MiB")
		}
		text = strings.ReplaceAll(text, e.Old, e.New)
	}
	return []byte(text), nil
}
func (n *Node) editMany(ctx context.Context, in EditInput) (Result, error) {
	if len(in.Files) > 16 || in.Path != "" || in.ExpectedSHA != "" || in.Old != "" || in.New != "" || in.ExpectedMatches != 0 {
		return nil, fail("invalid_batch_edit", "use 1-16 files or single-file fields, not both")
	}
	textBytes, editCount := 0, 0
	for _, f := range in.Files {
		if f.Path == "" || len(f.ExpectedSHA) != 64 || len(f.Edits) == 0 {
			return nil, fail("invalid_batch_edit", "each file requires path, expected_sha256 and edits")
		}
		editCount += len(f.Edits)
		for _, e := range f.Edits {
			textBytes += len(e.Old) + len(e.New)
		}
	}
	if editCount > 128 || textBytes > 1<<20 {
		return nil, fail("input_too_large", "batch permits 128 edits and 1 MiB of replacement text")
	}
	return n.mutation(ctx, in.WorkID, in.OperationID, "edit_batch", in, true, func(w Work) (Result, error) {
		prepared := []preparedFile{}
		seen := map[string]bool{}
		memory := 0
		for i, f := range in.Files {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			path, err := resolve(w.Path, f.Path, false)
			if err != nil {
				return nil, err
			}
			if seen[path] {
				return nil, fail("duplicate_path", "combine edits for the same canonical path into one file entry")
			}
			seen[path] = true
			data, st, err := loadFile(path, maxFileBytes)
			if err != nil {
				return nil, err
			}
			actual := digest(data)
			if actual != f.ExpectedSHA {
				return nil, &Fault{Code: "version_conflict", Message: "batch preflight found changed content; no files written", Details: Result{"path": path, "index": i, "expected_sha256": f.ExpectedSHA, "actual_sha256": actual, "applied_count": 0}}
			}
			after, err := patchText(data, f.Edits)
			if err != nil {
				return nil, &Fault{Code: "batch_preflight_failed", Message: err.Error(), Details: Result{"path": path, "index": i, "applied_count": 0}}
			}
			memory += len(data) + len(after)
			if memory > 16<<20 {
				return nil, fail("batch_too_large", "total original and replacement file content exceeds 16 MiB")
			}
			prepared = append(prepared, preparedFile{path, actual, after, st.Mode(), len(f.Edits)})
		}
		return applyPrepared(prepared, func(p preparedFile) error { return atomicWrite(p.path, p.after, p.mode, false, p.before) }), nil
	})
}

// Individual file replacement is atomic, the entire group is not. On a late
// conflict/crash do not roll back over somebody else's edits or claim all-or-none.
// A process crash leaves the existing mutation intent pending and non-replayable.
func applyPrepared(files []preparedFile, write func(preparedFile) error) Result {
	applied := []Result{}
	for i, p := range files {
		if err := write(p); err != nil {
			return Result{"state": "partial_or_unknown", "preflight_passed": true, "atomic_batch": false, "applied": applied, "applied_count": len(applied), "failed_index": i, "uncertain_path": p.path, "remaining_count": len(files) - i, "retry_safe": false, "error": ErrorResult(err)["error"], "_tool_error": true}
		}
		applied = append(applied, Result{"path": p.path, "before_sha256": p.before, "sha256": digest(p.after), "file_bytes": len(p.after), "edits": p.edits})
	}
	return Result{"state": "applied", "preflight_passed": true, "atomic_batch": false, "applied": applied, "applied_count": len(applied)}
}
