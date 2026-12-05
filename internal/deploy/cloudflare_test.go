package deploy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const testTunnelID = "12345678-1234-1234-1234-123456789abc"

type fakeCloud struct {
	s                          *httptest.Server
	state                      *State
	cfg                        cfConfig
	tunnel, dns, issuerDNS     bool
	creates, puts, dnsCreates  int
	failCreate, failDNS, drift bool
	conflict, issuerConflict   bool
	wrongZone                  bool
	token                      string
	sawKey, sawBearer          bool
}

func newFakeCloud(t *testing.T, s *State) *fakeCloud {
	t.Helper()
	f := &fakeCloud{state: s, token: strings.Repeat("fixture-token-", 4)}
	f.s = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authOK := r.Header.Get("Authorization") == "Bearer test-management-token"
		keyOK := r.Header.Get("X-Auth-Email") == "ops@example.test" && r.Header.Get("X-Auth-Key") == "test-global-api-key-value"
		if authOK {
			f.sawBearer = true
		}
		if keyOK {
			f.sawKey = true
		}
		if !authOK && !keyOK {
			t.Error("missing API authorization")
			w.WriteHeader(401)
			return
		}
		if r.URL.Query().Has("access_token") {
			t.Error("token leaked into query")
		}
		result := any(nil)
		path := r.URL.Path
		switch {
		case r.Method == "GET" && strings.HasPrefix(path, "/zones/") && !strings.Contains(path, "dns_records"):
			account := s.Profile.Tunnel.AccountID
			if f.wrongZone {
				account = "another"
			}
			result = map[string]any{"name": "example.test", "status": "active", "account": map[string]any{"id": account}}
		case r.Method == "GET" && strings.HasSuffix(path, "/cfd_tunnel"):
			items := []any{}
			if f.tunnel {
				items = append(items, map[string]any{"id": testTunnelID, "name": s.TunnelName, "config_src": "cloudflare"})
			}
			result = items
		case r.Method == "POST" && strings.HasSuffix(path, "/cfd_tunnel"):
			f.creates++
			f.tunnel = true
			var input map[string]any
			json.NewDecoder(r.Body).Decode(&input)
			if input["name"] != s.TunnelName || input["config_src"] != "cloudflare" {
				t.Error("non-remote or unstable tunnel identity")
			}
			if f.failCreate {
				f.failCreate = false
				w.WriteHeader(502)
				return
			}
			result = map[string]any{"id": testTunnelID, "name": s.TunnelName, "config_src": "cloudflare"}
		case r.Method == "GET" && strings.HasSuffix(path, "/"+testTunnelID):
			result = map[string]any{"id": testTunnelID, "name": s.TunnelName, "config_src": "cloudflare"}
		case r.Method == "GET" && strings.HasSuffix(path, "/configurations"):
			cfg := f.cfg
			if f.drift {
				cfg = cfConfig{Ingress: []ingress{{Hostname: "other.example.test", Service: "http://127.0.0.1:9999"}}}
			}
			result = map[string]any{"config": cfg}
		case r.Method == "PUT" && strings.HasSuffix(path, "/configurations"):
			f.puts++
			var input struct {
				Config cfConfig `json:"config"`
			}
			json.NewDecoder(r.Body).Decode(&input)
			f.cfg = input.Config
			result = map[string]any{"config": f.cfg}
		case r.Method == "GET" && strings.HasSuffix(path, "/dns_records"):
			name := r.URL.Query().Get("name")
			items := []any{}
			conflict := (name == "app.example.test" && f.conflict) || (name == "app-as.example.test" && f.issuerConflict)
			present := (name == "app.example.test" && f.dns) || (name == "app-as.example.test" && f.issuerDNS) || conflict
			if present {
				content := testTunnelID + ".cfargotunnel.com"
				if conflict {
					content = "other.example.test"
				}
				items = append(items, map[string]any{"id": "dns-" + name, "name": name, "type": "CNAME", "content": content, "proxied": true})
			}
			result = items
		case r.Method == "POST" && strings.HasSuffix(path, "/dns_records"):
			f.dnsCreates++
			var input map[string]any
			json.NewDecoder(r.Body).Decode(&input)
			name, _ := input["name"].(string)
			if name == "app.example.test" {
				f.dns = true
			}
			if name == "app-as.example.test" {
				f.issuerDNS = true
			}
			if f.failDNS {
				f.failDNS = false
				w.WriteHeader(502)
				return
			}
			result = map[string]any{"id": "dns-" + name}
		case r.Method == "GET" && strings.HasSuffix(path, "/token"):
			result = f.token
		default:
			t.Errorf("unexpected API operation %s %s", r.Method, path)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"success": true, "result": result})
	}))
	t.Cleanup(f.s.Close)
	return f
}

func apiFixture(t *testing.T) (*State, Runtime) {
	p := fixtureProfile(t)
	p.Tunnel = TunnelProfile{Mode: "api", AccountID: strings.Repeat("a", 32), ZoneID: strings.Repeat("b", 32), APITokenFile: "/unused/test-only-token-file"}
	s, u, e := openState(p)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(u)
	return s, Runtime{Application: "webcode", PublicURL: p.PublicURL, Origin: "http://" + p.Listen, IssuerOrigin: "http://" + p.IssuerListen}
}

func (f *fakeCloud) client() *cfClient {
	return &cfClient{base: f.s.URL, token: "test-management-token", http: f.s.Client()}
}
func (f *fakeCloud) keyClient() *cfClient {
	return &cfClient{base: f.s.URL, email: "ops@example.test", key: "test-global-api-key-value", http: f.s.Client()}
}

func TestNamedTunnelProvisioningIsRepeatable(t *testing.T) {
	s, r := apiFixture(t)
	f := newFakeCloud(t, s)
	for i := 0; i < 3; i++ {
		token, e := provisionWith(context.Background(), s, r, f.client())
		if e != nil || token != f.token {
			t.Fatal(e)
		}
	}
	if f.creates != 1 || f.puts != 1 || f.dnsCreates != 2 {
		t.Fatalf("repeated side effects: %d/%d/%d", f.creates, f.puts, f.dnsCreates)
	}
	if s.TunnelID != testTunnelID || s.DNSID == "" || s.IssuerDNSID == "" {
		t.Fatal("resource IDs not persisted")
	}
	saved, e := loadState(s.Profile.Directory)
	if e != nil || saved.TunnelID != s.TunnelID {
		t.Fatal("resource state missing", e)
	}
	if len(f.cfg.Ingress) != 3 || f.cfg.Ingress[0].Hostname != "app.example.test" || f.cfg.Ingress[1].Hostname != "app-as.example.test" || f.cfg.Ingress[2].Service != "http_status:404" {
		t.Fatal("route not confined to selected hostnames", f.cfg)
	}
	if _, ok := f.cfg.Ingress[0].OriginRequest["noTLSVerify"]; ok {
		t.Fatal("TLS verification disabled")
	}
}

func TestGlobalAPIKeyProvisioning(t *testing.T) {
	s, r := apiFixture(t)
	f := newFakeCloud(t, s)
	if _, e := provisionWith(context.Background(), s, r, f.keyClient()); e != nil {
		t.Fatal(e)
	}
	if !f.sawKey || f.sawBearer {
		t.Fatal("global API key was not used exclusively")
	}
}

func TestLostCloudflareWritesReconcileWithoutDuplicates(t *testing.T) {
	for _, phase := range []string{"tunnel", "dns"} {
		t.Run(phase, func(t *testing.T) {
			s, r := apiFixture(t)
			f := newFakeCloud(t, s)
			f.failCreate = phase == "tunnel"
			f.failDNS = phase == "dns"
			if _, e := provisionWith(context.Background(), s, r, f.client()); e == nil {
				t.Fatal("ambiguous write falsely passed")
			}
			loaded, e := loadState(s.Profile.Directory)
			if e != nil {
				t.Fatal(e)
			}
			f.state = loaded
			if _, e = provisionWith(context.Background(), loaded, r, f.client()); e != nil {
				t.Fatal(e)
			}
			if f.creates != 1 || f.dnsCreates != 2 {
				t.Fatal("lost response caused duplicate resources", f.creates, f.dnsCreates)
			}
		})
	}
}

func TestCloudflareRefusesUnrelatedChanges(t *testing.T) {
	t.Run("zone", func(t *testing.T) {
		s, r := apiFixture(t)
		f := newFakeCloud(t, s)
		f.wrongZone = true
		if _, e := provisionWith(context.Background(), s, r, f.client()); e == nil {
			t.Fatal("wrong zone accepted")
		}
		if f.creates != 0 {
			t.Fatal("wrong account was mutated")
		}
	})
	t.Run("dns_conflict", func(t *testing.T) {
		s, r := apiFixture(t)
		f := newFakeCloud(t, s)
		f.conflict = true
		if _, e := provisionWith(context.Background(), s, r, f.client()); e == nil {
			t.Fatal("unrelated DNS overwritten")
		}
		if f.dnsCreates != 0 {
			t.Fatal("DNS was mutated")
		}
	})
	t.Run("manual_ingress_change", func(t *testing.T) {
		s, r := apiFixture(t)
		f := newFakeCloud(t, s)
		if _, e := provisionWith(context.Background(), s, r, f.client()); e != nil {
			t.Fatal(e)
		}
		f.drift = true
		if _, e := provisionWith(context.Background(), s, r, f.client()); e == nil {
			t.Fatal("manual route changes overwritten")
		}
		if f.puts != 1 {
			t.Fatal("drift overwritten")
		}
	})
}

func TestCloudflareErrorsAreBoundedAndDoNotEchoSecrets(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
		body string
	}{
		{"provider_error", 403, `{"errors":[{"message":"VERY_PRIVATE_TOKEN"}]}`},
		{"oversized", 200, strings.Repeat("x", (2<<20)+1)},
		{"false_success", 200, `{"success":false,"errors":["VERY_PRIVATE_TOKEN"]}`},
		{"incomplete_page", 200, `{"success":true,"result":[],"result_info":{"total_count":101}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.code)
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()
			c := &cfClient{base: srv.URL, http: srv.Client()}
			var out any
			e := c.request(context.Background(), "GET", "/test", nil, &out)
			if e == nil || strings.Contains(e.Error(), "VERY_PRIVATE_TOKEN") {
				t.Fatal("unsafe error handling", e)
			}
		})
	}
}

func TestForbiddenLaunchAgentLabels(t *testing.T) {
	if e := assertSafeLabel("com.cpaplus-unified.cloudflared"); e == nil {
		t.Fatal("CPA tunnel label accepted")
	}
	if e := assertSafeLabel("dev.webcode.mac.app"); e != nil {
		t.Fatal(e)
	}
}
