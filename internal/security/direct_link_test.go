package security

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDirectLinkCanonicalCredentialAndSanitization(t *testing.T) {
	token := strings.Repeat("a1", 32)
	d, err := NewDirectLink(token)
	if err != nil {
		t.Fatal(err)
	}
	path := "/direct/" + token + "/mcp"
	calls := 0
	h := d.Protect(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/mcp" || r.RequestURI != "/mcp" || r.Header.Get("Referer") != "" {
			t.Error("credential not sanitized")
		}
		w.WriteHeader(204)
	}))
	for _, p := range []string{path + "/", "/direct/" + strings.Repeat("b2", 32) + "/mcp", path + "?x=y", path + "?", "/direct/short/mcp", "/direct//" + token + "/mcp", "/direct/../" + token + "/mcp", "/direct/%61" + token[1:] + "/mcp"} {
		r := httptest.NewRequest("POST", "https://wb.test"+p, nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 404 || w.Header().Get("Location") != "" || w.Header().Get("WWW-Authenticate") != "" {
			t.Errorf("noncanonical path: code=%d", w.Code)
		}
	}
	if calls != 0 {
		t.Fatal("invalid credential reached backend")
	}
	r := httptest.NewRequest("POST", "https://wb.test"+path, nil)
	r.Header.Set("Referer", "https://wb.test"+path)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 204 || calls != 1 || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("valid URL rejected")
	}
	r = httptest.NewRequest("POST", "https://wb.test"+path, nil)
	r.Header.Set("Origin", "https://stranger.test")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 403 || calls != 1 {
		t.Fatal("cross-origin mutation accepted")
	}
	for _, method := range []string{"GET", "POST", "DELETE"} {
		for _, origin := range []string{"null", "https://stranger.test", "https://wb.test/path", "https://user@wb.test"} {
			req := httptest.NewRequest(method, "https://wb.test"+path, nil)
			req.Header.Set("Origin", origin)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != 403 {
				t.Error("invalid Origin accepted")
			}
		}
	}
	var disabled *DirectLink
	w = httptest.NewRecorder()
	disabled.Protect(h).ServeHTTP(w, httptest.NewRequest("POST", "https://wb.test"+path, nil))
	if w.Code != 404 {
		t.Fatal("disabled link accepted")
	}
}

func TestDirectLinkPrivateFileAndStableReload(t *testing.T) {
	p := filepath.Join(t.TempDir(), "direct.key")
	token := strings.Repeat("b3", 32)
	if err := os.WriteFile(p, []byte(token+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	a, err := LoadDirectLink(p)
	if err != nil {
		t.Fatal(err)
	}
	b, err := LoadDirectLink(p)
	if err != nil || a.token != b.token {
		t.Fatal("reload changed link")
	}
	for _, v := range []string{"", "short", strings.Repeat("g", 64), strings.Repeat("A", 64), strings.Repeat("a", 66)} {
		if _, err := NewDirectLink(v); err == nil {
			t.Fatal("bad credential accepted")
		}
	}
	if _, err := LoadDirectLink("relative.key"); err == nil {
		t.Fatal("relative file accepted")
	}
	if err := os.Chmod(p, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadDirectLink(p); err == nil {
		t.Fatal("world-readable credential accepted")
	}
}
