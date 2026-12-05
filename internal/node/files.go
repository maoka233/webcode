package node

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

const maxFileBytes = 8 << 20

func loadFile(path string, max int64) ([]byte, os.FileInfo, error) {
	f, e := os.Open(path)
	if e != nil {
		return nil, nil, e
	}
	defer f.Close()
	st, e := f.Stat()
	if e != nil {
		return nil, nil, e
	}
	if !st.Mode().IsRegular() {
		return nil, nil, fail("not_regular_file", "read/edit requires a regular file; use search to find files")
	}
	if st.Size() > max {
		return nil, nil, fail("file_too_large", fmt.Sprintf("file exceeds %d bytes; use a scoped command for large data", max))
	}
	b, e := io.ReadAll(io.LimitReader(f, max+1))
	if len(b) > int(max) {
		return nil, nil, fail("file_too_large", "file grew beyond limit while reading")
	}
	return b, st, e
}
func (n *Node) Read(ctx context.Context, in ReadInput) (Result, error) {
	if err := validateDetailRules("", in.KnownRules); err != nil {
		return nil, err
	}
	if len(in.Files) > 0 {
		return n.readMany(ctx, in)
	}
	if in.Path == "" {
		return nil, fail("invalid_arguments", "path or files is required")
	}
	r, err := n.readOne(ctx, in)
	if err == nil {
		compactRules(r, in.KnownRules)
	}
	return r, err
}
func (n *Node) readOne(ctx context.Context, in ReadInput) (Result, error) {
	w, e := n.Work(ctx, in.WorkID)
	if e != nil {
		return nil, e
	}
	path, e := resolve(w.Path, in.Path, false)
	if e != nil {
		return nil, e
	}
	b, _, e := loadFile(path, maxFileBytes)
	if e != nil {
		return nil, e
	}
	result := Result{"work_id": w.ID, "path": path, "sha256": digest(b), "file_bytes": len(b), "rules": rulesFor(w.Path, path)}
	mime := http.DetectContentType(b)
	if mime == "image/png" || mime == "image/jpeg" || mime == "image/webp" {
		if len(b) > 2<<20 {
			return nil, fail("image_too_large", "image exceeds 2 MiB; resize into a separate file first")
		}
		result["mime_type"] = mime
		result["_image"] = b
		return result, nil
	}
	if !utf8.Valid(b) || bytes.IndexByte(b, 0) >= 0 {
		return nil, fail("binary_file", "text read requires UTF-8 without NUL; supported images are PNG, JPEG and WebP")
	}
	if len(b) == 0 {
		result["content"] = ""
		result["total_lines"] = 0
		result["truncated"] = false
		return result, nil
	}
	start := in.StartLine
	if start <= 0 {
		start = 1
	}
	maxLines := bounded(in.MaxLines, 200, 1000)
	maxBytes := bounded(in.MaxBytes, 65536, 262144)
	var text strings.Builder
	end, total, added := start-1, 0, 0
	collecting := true
	// Scan line boundaries without allocating one string/slice per line.
	for pos := 0; pos < len(b); {
		length := bytes.IndexByte(b[pos:], '\n')
		if length < 0 {
			length = len(b) - pos
		} else {
			length++
		}
		total++
		if total >= start && collecting {
			if added >= maxLines || text.Len()+length > maxBytes {
				if added == 0 {
					return nil, fail("line_too_long", "one line exceeds max_bytes; raise max_bytes or use a scoped command")
				}
				collecting = false
			} else {
				text.Write(b[pos : pos+length])
				end = total
				added++
			}
		}
		pos += length
	}
	if start > total+1 {
		return nil, fail("invalid_range", "start_line exceeds end of file")
	}
	result["content"] = text.String()
	result["start_line"] = start
	result["end_line"] = end
	result["total_lines"] = total
	result["truncated"] = end < total
	if end < total {
		result["next_line"] = end + 1
	}
	return result, nil
}
func atomicWrite(path string, b []byte, mode os.FileMode, createOnly bool, expected string) error {
	if e := os.MkdirAll(filepath.Dir(path), 0755); e != nil {
		return e
	}
	f, e := os.CreateTemp(filepath.Dir(path), ".webcode-write-*")
	if e != nil {
		return e
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if e = f.Chmod(mode.Perm()); e == nil {
		_, e = f.Write(b)
	}
	if e == nil {
		e = f.Sync()
	}
	ce := f.Close()
	if e == nil {
		e = ce
	}
	if e != nil {
		return e
	}
	if createOnly {
		if e = os.Link(tmp, path); e != nil {
			if os.IsExist(e) {
				return fail("version_conflict", "file was created concurrently")
			}
			return e
		}
	} else {
		latest, _, err := loadFile(path, maxFileBytes)
		if err != nil {
			return err
		}
		if digest(latest) != expected {
			return fail("version_conflict", "file changed during edit; reread before modifying")
		}
		if e = os.Rename(tmp, path); e != nil {
			return e
		}
	}
	return syncDirectory(filepath.Dir(path))
}
func (n *Node) Write(ctx context.Context, in WriteInput) (Result, error) {
	budget, err := leaseBudget(in.LeaseWaitMS)
	if err != nil {
		return nil, err
	}
	in.LeaseWaitMS = nil
	return withWorkspaceWait(ctx, budget, func() (Result, error) { return n.writeOnce(ctx, in) })
}
func (n *Node) writeOnce(ctx context.Context, in WriteInput) (Result, error) {
	if e := requireLimit(in.Content, maxFileBytes, "content"); e != nil {
		return nil, e
	}
	return n.mutation(ctx, in.WorkID, in.OperationID, "write", in, true, func(w Work) (Result, error) {
		path, e := resolve(w.Path, in.Path, true)
		if e != nil {
			return nil, e
		}
		existing, st, e := loadFile(path, maxFileBytes)
		create := os.IsNotExist(e)
		if e != nil && !create {
			return nil, e
		}
		mode := os.FileMode(0644)
		if create {
			if in.ExpectedSHA != "" {
				return nil, fail("version_conflict", "expected existing file is missing")
			}
		} else {
			if in.ExpectedSHA == "" || digest(existing) != in.ExpectedSHA {
				return nil, fail("version_conflict", "existing file requires its current SHA-256")
			}
			mode = st.Mode()
		}
		if e = atomicWrite(path, []byte(in.Content), mode, create, in.ExpectedSHA); e != nil {
			return nil, e
		}
		return Result{"work_id": w.ID, "path": path, "sha256": digest([]byte(in.Content)), "file_bytes": len(in.Content), "created": create}, nil
	})
}
func (n *Node) Edit(ctx context.Context, in EditInput) (Result, error) {
	budget, err := leaseBudget(in.LeaseWaitMS)
	if err != nil {
		return nil, err
	}
	in.LeaseWaitMS = nil
	return withWorkspaceWait(ctx, budget, func() (Result, error) {
		if len(in.Files) > 0 {
			return n.editMany(ctx, in)
		}
		return n.editOnce(ctx, in)
	})
}
func (n *Node) editOnce(ctx context.Context, in EditInput) (Result, error) {
	if in.Old == "" || in.ExpectedSHA == "" {
		return nil, fail("invalid_arguments", "old text and expected_sha256 are required")
	}
	if len(in.Old) > maxFileBytes || len(in.New) > maxFileBytes {
		return nil, fail("input_too_large", "edit text exceeds 8 MiB")
	}
	return n.mutation(ctx, in.WorkID, in.OperationID, "edit", legacyEdit(in), true, func(w Work) (Result, error) {
		path, e := resolve(w.Path, in.Path, false)
		if e != nil {
			return nil, e
		}
		b, st, e := loadFile(path, maxFileBytes)
		if e != nil {
			return nil, e
		}
		if digest(b) != in.ExpectedSHA {
			return nil, fail("version_conflict", "file changed since read; current SHA-256 is "+digest(b))
		}
		count := strings.Count(string(b), in.Old)
		expected := in.ExpectedMatches
		if expected <= 0 {
			expected = 1
		}
		if count != expected {
			return nil, fail("match_conflict", fmt.Sprintf("expected %d exact matches, found %d", expected, count))
		}
		size := int64(len(b)) + int64(count)*(int64(len(in.New))-int64(len(in.Old)))
		if size > maxFileBytes {
			return nil, fail("file_too_large", "edited file would exceed 8 MiB")
		}
		changed := []byte(strings.ReplaceAll(string(b), in.Old, in.New))
		if e = atomicWrite(path, changed, st.Mode(), false, in.ExpectedSHA); e != nil {
			return nil, e
		}
		return Result{"work_id": w.ID, "path": path, "before_sha256": in.ExpectedSHA, "sha256": digest(changed), "replacements": count, "file_bytes": len(changed)}, nil
	})
}
func (n *Node) Search(ctx context.Context, in SearchInput) (Result, error) {
	if err := validateDetailRules("", in.KnownRules); err != nil {
		return nil, err
	}
	r, err := n.searchOnce(ctx, in)
	if err == nil {
		compactRules(r, in.KnownRules)
	}
	return r, err
}
func (n *Node) searchOnce(ctx context.Context, in SearchInput) (Result, error) {
	if in.Query == "" {
		return nil, fail("invalid_arguments", "query cannot be empty")
	}
	if e := requireLimit(in.Query, 4096, "query"); e != nil {
		return nil, e
	}
	mode := in.Mode
	if mode == "" {
		mode = "content"
	}
	if mode != "files" && mode != "content" {
		return nil, fail("invalid_arguments", "mode must be files or content")
	}
	w, e := n.Work(ctx, in.WorkID)
	if e != nil {
		return nil, e
	}
	root, e := resolve(w.Path, in.Path, false)
	if e != nil {
		return nil, e
	}
	var re *regexp.Regexp
	if in.Regex {
		re, e = regexp.Compile(in.Query)
		if e != nil {
			return nil, fail("invalid_regex", e.Error())
		}
	}
	matches := func(s string) bool {
		if re != nil {
			return re.MatchString(s)
		}
		return strings.Contains(s, in.Query)
	}
	limit := bounded(in.Limit, 50, 200)
	results := []Result{}
	visited, skipped, bytesOut := 0, 0, 0
	truncated := false
	skipDirs := map[string]bool{".git": true, "node_modules": true, ".webcode": true, "vendor": true, "target": true, "bin": true, "dist": true}
	e = filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if walkErr != nil {
			skipped++
			return nil
		}
		visited++
		if visited > 10000 {
			truncated = true
			return fs.SkipAll
		}
		if path != root && ((!in.IncludeHidden && strings.HasPrefix(d.Name(), ".")) || skipDirs[d.Name()]) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		rel, err := filepath.Rel(w.Path, path)
		if err != nil {
			return err
		}
		if mode == "files" {
			if matches(rel) {
				results = append(results, Result{"path": rel})
			}
		} else {
			b, _, err := loadFile(path, 1<<20)
			if err != nil || !utf8.Valid(b) || bytes.IndexByte(b, 0) >= 0 {
				skipped++
				return nil
			}
			for line, text := range strings.Split(string(b), "\n") {
				if matches(text) {
					cut := len(text) > 1024
					if cut {
						text = strings.ToValidUTF8(text[:1024], "�")
					}
					results = append(results, Result{"path": rel, "line": line + 1, "text": text, "text_truncated": cut})
					bytesOut += len(text) + len(rel)
					if len(results) > limit || bytesOut > 131072 {
						truncated = true
						return fs.SkipAll
					}
				}
			}
		}
		if len(results) > limit {
			truncated = true
			return fs.SkipAll
		}
		return nil
	})
	if e != nil {
		return nil, e
	}
	if len(results) > limit {
		results = results[:limit]
	}
	return Result{"work_id": w.ID, "matches": results, "truncated": truncated, "visited_entries": visited, "skipped_files": skipped, "rules": rulesFor(w.Path, root), "limitations": "skips symlinks, files over 1 MiB, binary files and common build/dependency directories; narrow the query when truncated"}, nil
}
