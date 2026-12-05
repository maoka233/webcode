package transport

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPeekabooToolDiscoveryPreservesCanonicalContract(t *testing.T) {
	unixOnly(t)
	f := setup(t)
	w := newWork(t, f, "peek-open")
	dir := t.TempDir()
	cli := filepath.Join(dir, "peekaboo")
	if err := os.WriteFile(cli, []byte("#!/bin/sh\nexit 99\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("WEBCODE_COMPUTER", "1")
	t.Setenv("WEBCODE_COMPUTER_BACKEND", "peekaboo")
	t.Setenv("WEBCODE_PEEKABOO_CLI", cli)
	t.Setenv("WEBCODE_PEEKABOO_SOCKET", filepath.Join(dir, "unused.sock"))
	help := call(t, f.session, "computer_observe", map[string]any{"work_id": w, "tool": "help"})
	tools := help["tools"].(map[string]any)
	for _, name := range []string{"see", "apps", "windows", "click", "type", "focus_window", "menu_click"} {
		if tools[name] == nil {
			t.Fatal("missing delegated tool", name)
		}
	}
	// Help must not run the CLI (the fixture exits 99).
	all, err := f.session.ListTools(context.Background(), nil)
	if err != nil || len(all.Tools) != 13 {
		t.Fatal(all, err)
	}
	for _, tool := range all.Tools {
		if strings.HasPrefix(tool.Name, "computer_") {
			schema := tool.InputSchema.(map[string]any)
			props := schema["properties"].(map[string]any)
			for _, key := range []string{"backend", "tool", "arguments"} {
				if props[key] == nil {
					t.Fatal("missing tool argument", key)
				}
			}
		}
	}
	wantError(t, f.session, "computer_observe", map[string]any{"work_id": w, "tool": "click"}, "desktop_write_requires_act")
}
func TestPeekabooFailedObservationHasErrorEnvelopeAndNoImage(t *testing.T) {
	unixOnly(t)
	f := setup(t)
	w := newWork(t, f, "peek-open")
	dir, err := os.MkdirTemp("", "wb-pkb-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	cli := filepath.Join(dir, "peekaboo")
	socket := filepath.Join(dir, "bridge.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	body := "#!/bin/sh\nprintf '%s' '{\"success\":false,\"error\":{\"code\":\"CAPTURE_FAILED\",\"message\":\"locked test fixture\"}}'\nexit 1\n"
	if err = os.WriteFile(cli, []byte(body), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("WEBCODE_COMPUTER", "1")
	t.Setenv("WEBCODE_COMPUTER_BACKEND", "peekaboo")
	t.Setenv("WEBCODE_PEEKABOO_CLI", cli)
	t.Setenv("WEBCODE_PEEKABOO_SOCKET", socket)
	r, out, err := invoke(f.session, "computer_observe", map[string]any{"work_id": w, "tool": "see", "arguments": map[string]any{"app": "dev.owned.test"}})
	if err != nil || !r.IsError || out["state"] != "observation_failed" || out["observation_id"] != nil {
		t.Fatal(r, out, err)
	}
	raw := out["backend_result"].(map[string]any)
	if raw["error"].(map[string]any)["code"] != "CAPTURE_FAILED" {
		t.Fatal("lost backend failure", out)
	}
}
