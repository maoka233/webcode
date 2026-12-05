package security

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/modelcontextprotocol/go-sdk/auth"
)

func TestJWKSLoopbackKeepsCanonicalIdentityAndBypassesProxy(t *testing.T) {
	f := newOAuthFixture(t)
	var localCalls, proxyCalls atomic.Int32
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		localCalls.Add(1)
		if r.Method != "GET" || r.URL.Path != "/jwks" || r.Host != "keys.example.test:9443" {
			t.Errorf("wrong local JWKS request: method=%s path=%s host=%s", r.Method, r.URL.Path, r.Host)
			http.Error(w, "wrong canonical Host", 403)
			return
		}
		_ = json.NewEncoder(w).Encode(f.keys)
	}))
	defer local.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyCalls.Add(1)
		http.Error(w, "must not use proxy", 502)
	}))
	defer proxy.Close()
	proxyURL, _ := url.Parse(proxy.URL)
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("HTTPS_PROXY", proxy.URL)
	t.Setenv("NO_PROXY", "")
	injectedTransport := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
	defer injectedTransport.CloseIdleConnections()
	injected := &http.Client{Transport: injectedTransport, Timeout: time.Minute}
	c := f.resource.config
	c.Issuer = "https://issuer.example.test"
	c.JWKSURL = "https://keys.example.test:9443/jwks"
	c.JWKSLoopbackURL = local.URL + "/jwks"
	var err error
	f.resource, err = NewResourceServer(c, injected)
	if err != nil {
		t.Fatal(err)
	}
	defer f.resource.client.CloseIdleConnections()
	if f.resource.client.Timeout != 5*time.Second || injected.Timeout != time.Minute || injected.Transport != injectedTransport {
		t.Fatal("local timeout missing or caller's client mutated")
	}
	if tr, ok := f.resource.client.Transport.(*http.Transport); !ok || tr.Proxy != nil {
		t.Fatal("local transport must explicitly disable proxies")
	}
	if _, err = f.resource.Verify(context.Background(), f.token(nil, "rn:control"), nil); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*jwt.Claims){
		"issuer":   func(c *jwt.Claims) { c.Issuer = local.URL },
		"audience": func(c *jwt.Claims) { c.Audience = jwt.Audience{local.URL + "/mcp"} },
		"owner":    func(c *jwt.Claims) { c.Subject = "another-owner" },
		"expired":  func(c *jwt.Claims) { c.Expiry = jwt.NewNumericDate(time.Now().Add(-time.Minute)) },
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := f.resource.Verify(context.Background(), f.token(change, "rn:control"), nil); !errors.Is(err, auth.ErrInvalidToken) {
				t.Fatalf("invalid canonical identity accepted: %v", err)
			}
		})
	}
	for scope, status := range map[string]int{"rn:control": 204, "rn:read": 403} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", c.Resource, nil)
		r.Header.Set("Authorization", "Bearer "+f.token(nil, scope))
		f.resource.Protect(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })).ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("scope=%s status=%d", scope, w.Code)
		}
	}
	w := httptest.NewRecorder()
	f.resource.Metadata().ServeHTTP(w, httptest.NewRequest("GET", f.resource.metadataURL, nil))
	var metadata struct {
		Resource string   `json:"resource"`
		Servers  []string `json:"authorization_servers"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &metadata); err != nil || metadata.Resource != c.Resource || len(metadata.Servers) != 1 || metadata.Servers[0] != c.Issuer {
		t.Fatal("loopback address leaked into canonical OAuth metadata")
	}
	if localCalls.Load() != 1 || proxyCalls.Load() != 0 {
		t.Fatalf("local=%d proxy=%d", localCalls.Load(), proxyCalls.Load())
	}
}

func TestJWKSLoopbackRejectsRedirectAndUnsafeConfiguration(t *testing.T) {
	f := newOAuthFixture(t)
	var redirected atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { redirected.Add(1); _ = json.NewEncoder(w).Encode(f.keys) }))
	defer target.Close()
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/jwks", http.StatusFound)
	}))
	defer local.Close()
	c := f.resource.config
	c.JWKSURL = "https://issuer.example.test/jwks"
	c.JWKSLoopbackURL = local.URL + "/jwks"
	s, err := NewResourceServer(c, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.client.CloseIdleConnections()
	if _, err := s.Verify(context.Background(), f.token(nil, "rn:control"), nil); !errors.Is(err, auth.ErrInvalidToken) || redirected.Load() != 0 {
		t.Fatal("JWKS redirect was followed or accepted")
	}
	for name, change := range map[string]func(*OAuthConfig){
		"DNS":               func(c *OAuthConfig) { c.JWKSLoopbackURL = "http://localhost:7363/jwks" },
		"nonlocal":          func(c *OAuthConfig) { c.JWKSLoopbackURL = "http://192.168.1.1:7363/jwks" },
		"wrong_path":        func(c *OAuthConfig) { c.JWKSLoopbackURL = local.URL + "/other" },
		"encoded_canonical": func(c *OAuthConfig) { c.JWKSURL = "https://issuer.example.test/%6awks" },
		"plain_canonical":   func(c *OAuthConfig) { c.JWKSURL = "http://127.0.0.1:7363/jwks" },
		"plain_issuer":      func(c *OAuthConfig) { c.Issuer = "http://127.0.0.1:7363" },
		"plain_resource":    func(c *OAuthConfig) { c.Resource = "http://127.0.0.1:7365/mcp" },
	} {
		t.Run(name, func(t *testing.T) {
			bad := c
			change(&bad)
			if _, err := NewResourceServer(bad, nil); err == nil {
				t.Fatal("unsafe loopback configuration accepted")
			}
		})
	}
}
