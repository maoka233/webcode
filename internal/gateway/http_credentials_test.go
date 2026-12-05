package gateway

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"webcode/internal/security"
	"webcode/internal/transport"
)

type requestFunc func(*http.Request) (*http.Response, error)

func (f requestFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestGatewayNeverForwardsClientOrOtherNodeCredentials(t *testing.T) {
	own := strings.Repeat("d", 64)
	credential, _ := security.NewNodeCredential(own)
	for _, withCredential := range []bool{false, true} {
		req, _ := http.NewRequest("POST", "https://node.example/mcp", nil)
		for _, h := range []string{"Authorization", "Cookie", "Proxy-Authorization", "Referer", security.NodeCredentialHeader, "CF-Access-Client-Id", "CF-Access-Client-Secret", "Cf-Access-Jwt-Assertion"} {
			req.Header.Set(h, "USER_SECRET")
		}
		tr := &pinnedTransport{nodeID: "mac", instanceID: "inst_test"}
		if withCredential {
			tr.credentials = &httpsCredentials{node: credential, accessID: "owned.id", accessSecret: "owned.secret"}
		}
		tr.base = requestFunc(func(r *http.Request) (*http.Response, error) {
			for _, h := range []string{"Authorization", "Cookie", "Proxy-Authorization", "Referer", "Cf-Access-Jwt-Assertion"} {
				if r.Header.Get(h) != "" {
					t.Errorf("leaked %s", h)
				}
			}
			want := ""
			if withCredential {
				want = own
			}
			if r.Header.Get(security.NodeCredentialHeader) != want {
				t.Fatal("wrong gateway credential")
			}
			if withCredential {
				if r.Header.Get("CF-Access-Client-Id") != "owned.id" || r.Header.Get("CF-Access-Client-Secret") != "owned.secret" {
					t.Fatal("Access credential passthrough")
				}
			} else if r.Header.Get("CF-Access-Client-Id") != "" || r.Header.Get("CF-Access-Client-Secret") != "" {
				t.Fatal("Access headers leaked to mTLS peer")
			}
			if r.Header.Get(transport.NodeHeader) != "mac" || r.Header.Get(transport.InstanceHeader) != "inst_test" {
				t.Fatal("identity lost")
			}
			h := http.Header{}
			h.Set(transport.NodeHeader, "mac")
			h.Set(transport.InstanceHeader, "inst_test")
			return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		})
		res, err := tr.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if req.Header.Get(security.NodeCredentialHeader) != "USER_SECRET" {
			t.Fatal("caller request mutated")
		}
	}
}
