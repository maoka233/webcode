package security

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestNodeCredentialFileValidation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "node.token")
	value := strings.Repeat("a", 64)
	if err := os.WriteFile(path, []byte(value+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadNodeCredential(path); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{"short": "abc", "upper": strings.Repeat("A", 64), "newline": value + "\nX-Evil: value", "long": strings.Repeat("a", 5000), "space": value + " ", "invalid": strings.Repeat("z", 64)} {
		t.Run(name, func(t *testing.T) {
			os.WriteFile(path, []byte(data), 0600)
			if _, err := LoadNodeCredential(path); err == nil {
				t.Fatal("bad secret accepted")
			}
		})
	}
	os.WriteFile(path, []byte(value), 0600)
	if runtime.GOOS != "windows" {
		os.Chmod(path, 0644)
		if _, err := LoadNodeCredential(path); err == nil {
			t.Fatal("public secret accepted")
		}
		os.Chmod(path, 0600)
		link := filepath.Join(dir, "link")
		if err := os.Symlink(path, link); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadNodeCredential(link); err == nil {
			t.Fatal("symlink secret accepted")
		}
	}
	for _, file := range []string{"relative.token", dir, filepath.Join(dir, "missing")} {
		if _, err := LoadNodeCredential(file); err == nil {
			t.Fatal("invalid file accepted")
		}
	}
}
func TestNodeCredentialIdentityAndOAuthSeparation(t *testing.T) {
	token := strings.Repeat("a", 64)
	credential, _ := NewNodeCredential(token)
	nodeID := "mac"
	instance := "inst_" + strings.Repeat("b", 32)
	hits, fallback := 0, 0
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		for _, h := range []string{NodeCredentialHeader, "Authorization", "Cookie", "Proxy-Authorization", "CF-Access-Client-Id", "CF-Access-Client-Secret", "Cf-Access-Jwt-Assertion"} {
			if r.Header.Get(h) != "" {
				t.Errorf("credential leaked to tools: %s", h)
			}
		}
		w.WriteHeader(204)
	})
	oauth := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallback++
		if r.Header.Get("Authorization") != "Bearer USER" {
			t.Fatal("OAuth changed")
		}
		w.WriteHeader(202)
	})
	for _, hasOAuth := range []bool{false, true} {
		var other http.Handler
		if hasOAuth {
			other = oauth
		}
		handler := credential.Protect(next, other, nodeID, instance)
		for name, tc := range map[string]struct {
			token     string
			node      string
			instance  string
			duplicate bool
			want      int
		}{
			"good": {token, nodeID, instance, false, 204}, "wrong": {strings.Repeat("c", 64), nodeID, instance, false, 401}, "empty": {"", nodeID, instance, false, 401}, "duplicate": {token, nodeID, instance, true, 401}, "no_pin": {token, "", "", false, 409}, "wrong_pin": {token, nodeID, "inst_" + strings.Repeat("d", 32), false, 409},
		} {
			t.Run(name, func(t *testing.T) {
				r := httptest.NewRequest("POST", "https://node.example/mcp", nil)
				r.Header.Set(NodeCredentialHeader, tc.token)
				if tc.duplicate {
					r.Header.Add(NodeCredentialHeader, tc.token)
				}
				r.Header.Set("X-RN-Node-ID", tc.node)
				r.Header.Set("X-RN-Instance-ID", tc.instance)
				for _, h := range []string{"Authorization", "Cookie", "Proxy-Authorization", "CF-Access-Client-Id", "CF-Access-Client-Secret", "Cf-Access-Jwt-Assertion"} {
					r.Header.Set(h, "Bearer USER")
				}
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, r)
				if w.Code != tc.want {
					t.Fatalf("want %d got %d", tc.want, w.Code)
				}
				if strings.Contains(w.Body.String(), token) {
					t.Fatal("secret leaked")
				}
			})
		}
		r := httptest.NewRequest("POST", "https://node.example/mcp", nil)
		r.Header.Set("Authorization", "Bearer USER")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		want := 401
		if hasOAuth {
			want = 202
		}
		if w.Code != want {
			t.Fatalf("OAuth separation: %d", w.Code)
		}
	}
	if hits != 2 || fallback != 1 {
		t.Fatalf("unexpected tool/fallback calls: %d/%d", hits, fallback)
	}
}
