package security

import "testing"

func TestLoopbackHTTPURL(t *testing.T) {
	for _, raw := range []string{"http://127.0.0.1:7361/mcp", "http://127.0.0.2:1/mcp", "http://[::1]:65535/mcp"} {
		if u, err := LoopbackHTTPURL(raw, "/mcp"); err != nil || u.String() != raw {
			t.Errorf("valid local URL %q: %v", raw, err)
		}
	}
	for _, raw := range []string{
		"http://localhost:7361/mcp", "http://example.test:7361/mcp", "http://127.0.0.1.example.test:7361/mcp",
		"http://0.0.0.0:7361/mcp", "http://192.168.1.1:7361/mcp", "http://[::]:7361/mcp", "http://[fe80::1%25lo0]:7361/mcp",
		"https://127.0.0.1:7361/mcp", "HTTP://127.0.0.1:7361/mcp", "http://user:pass@127.0.0.1:7361/mcp",
		"http://127.0.0.1/mcp", "http://127.0.0.1:/mcp", "http://127.0.0.1:0/mcp", "http://127.0.0.1:65536/mcp",
		"http://127.0.0.1:07361/mcp", "http://127.0.0.1:-1/mcp", "http://127.0.0.1:abc/mcp", "http://127.0.0.1:+80/mcp",
		"http://127.0.0.1:7361/mcp?", "http://127.0.0.1:7361/mcp?x=1", "http://127.0.0.1:7361/mcp#", "http://127.0.0.1:7361/mcp#x",
		"http://127.0.0.1:7361/%6dcp", "http://127.0.0.1:7361/mcp/", "http://127.0.0.1:7361/other", "http://127.0.0.1:7361/a/../mcp",
		"//127.0.0.1:7361/mcp", "http:127.0.0.1:7361/mcp", "http://[127.0.0.1]:7361/mcp",
	} {
		t.Run(raw, func(t *testing.T) {
			if _, err := LoopbackHTTPURL(raw, "/mcp"); err == nil {
				t.Fatal("unsafe or noncanonical local URL accepted")
			}
		})
	}
}
