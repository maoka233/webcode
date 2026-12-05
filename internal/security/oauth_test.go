package security

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/modelcontextprotocol/go-sdk/auth"
)

type oauthFixture struct {
	t        *testing.T
	server   *httptest.Server
	resource *ResourceServer
	private  ed25519.PrivateKey
	mu       sync.Mutex
	keys     jose.JSONWebKeySet
	fetches  atomic.Int32
	outage   bool
}

func newOAuthFixture(t *testing.T) *oauthFixture {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	f := &oauthFixture{t: t, private: private, keys: jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: public, KeyID: "key-1", Algorithm: "EdDSA", Use: "sig"}}}}
	f.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.fetches.Add(1)
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.outage {
			http.Error(w, "offline", http.StatusServiceUnavailable)
			return
		}
		if r.URL.Path != "/jwks" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(f.keys)
	}))
	t.Cleanup(f.server.Close)
	c := OAuthConfig{Resource: "https://rn.example.test/mcp", Issuer: f.server.URL + "/issuer", JWKSURL: f.server.URL + "/jwks", Subject: "owner-1", Scopes: []string{"rn:control"}}
	f.resource, err = NewResourceServer(c, f.server.Client())
	if err != nil {
		t.Fatal(err)
	}
	return f
}
func (f *oauthFixture) token(change func(*jwt.Claims), scope string) string {
	f.t.Helper()
	claims := jwt.Claims{Issuer: f.resource.config.Issuer, Subject: "owner-1", Audience: jwt.Audience{f.resource.config.Resource}, Expiry: jwt.NewNumericDate(time.Now().Add(time.Minute)), IssuedAt: jwt.NewNumericDate(time.Now().Add(-time.Second))}
	if change != nil {
		change(&claims)
	}
	return signClaims(f.t, f.private, "key-1", claims, map[string]any{"scope": scope})
}
func signClaims(t *testing.T, key ed25519.PrivateKey, kid string, claims jwt.Claims, custom any) string {
	t.Helper()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.EdDSA, Key: jose.JSONWebKey{Key: key, KeyID: kid}}, (&jose.SignerOptions{}).WithType("at+jwt"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := jwt.Signed(signer).Claims(claims).Claims(custom).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
func TestOAuthAccessTokenValidation(t *testing.T) {
	f := newOAuthFixture(t)
	cases := []struct {
		name   string
		change func(*jwt.Claims)
	}{
		{"wrong_issuer", func(c *jwt.Claims) { c.Issuer = "https://other.example" }},
		{"wrong_audience", func(c *jwt.Claims) { c.Audience = jwt.Audience{"other-client"} }},
		{"missing_audience", func(c *jwt.Claims) { c.Audience = nil }},
		{"wrong_owner", func(c *jwt.Claims) { c.Subject = "another-user" }},
		{"missing_subject", func(c *jwt.Claims) { c.Subject = "" }},
		{"expired", func(c *jwt.Claims) { c.Expiry = jwt.NewNumericDate(time.Now().Add(-time.Minute)) }},
		{"missing_expiration", func(c *jwt.Claims) { c.Expiry = nil }},
		{"future_not_before", func(c *jwt.Claims) { c.NotBefore = jwt.NewNumericDate(time.Now().Add(time.Minute)) }},
		{"future_issued_at", func(c *jwt.Claims) { c.IssuedAt = jwt.NewNumericDate(time.Now().Add(time.Minute)) }},
	}
	good := f.token(nil, "rn:control")
	info, err := f.resource.Verify(context.Background(), good, nil)
	if err != nil || info.UserID != "owner-1" || len(info.Scopes) != 1 {
		t.Fatalf("valid token: %#v %v", info, err)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := f.resource.Verify(context.Background(), f.token(tc.change, "rn:control"), nil)
			if !errors.Is(err, auth.ErrInvalidToken) {
				t.Fatalf("accepted invalid token: %v", err)
			}
		})
	}
	for _, raw := range []string{"", "not.jwt", strings.Repeat("a", 16385), good[:len(good)-12] + "AAAAAAAAAAAA", "eyJhbGciOiJub25lIn0.e30."} {
		if _, err := f.resource.Verify(context.Background(), raw, nil); !errors.Is(err, auth.ErrInvalidToken) {
			t.Fatalf("accepted malformed token: %v", err)
		}
	}
	if n := f.fetches.Load(); n != 1 {
		t.Fatalf("known kid unnecessarily refetched %d times", n)
	}
}
func TestOAuthDiscoveryAndChallenges(t *testing.T) {
	f := newOAuthFixture(t)
	allowed := 0
	protected := f.resource.Protect(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info := auth.TokenInfoFromContext(r.Context())
		if info == nil || info.UserID != "owner-1" {
			t.Error("lost authenticated identity")
		}
		allowed++
		w.WriteHeader(http.StatusNoContent)
	}))
	tests := []struct {
		name, token string
		status      int
		challenge   string
	}{
		{"missing", "", 401, "invalid_token"},
		{"invalid", "bad", 401, "invalid_token"},
		{"insufficient_scope", f.token(nil, "rn:read"), 403, "insufficient_scope"},
		{"valid", f.token(nil, "rn:control"), 204, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("POST", "https://rn.example.test/mcp", nil)
			if tc.token != "" {
				r.Header.Set("Authorization", "Bearer "+tc.token)
			}
			w := httptest.NewRecorder()
			protected.ServeHTTP(w, r)
			if w.Code != tc.status {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			if tc.challenge != "" {
				h := w.Header().Get("WWW-Authenticate")
				for _, s := range []string{tc.challenge, "resource_metadata=", f.resource.metadataURL, "rn:control"} {
					if !strings.Contains(h, s) {
						t.Errorf("missing %q in %s", s, h)
					}
				}
			}
		})
	}
	if allowed != 1 {
		t.Fatalf("unauthorized requests reached handler: %d", allowed)
	}
	for _, bad := range []string{"https://rn.example.test/mcp?access_token=secret", "https://rn.example.test/mcp?access_token="} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", bad, nil)
		protected.ServeHTTP(w, r)
		if w.Code != 400 {
			t.Fatalf("query token status=%d", w.Code)
		}
	}
	dup := httptest.NewRequest("POST", "https://rn.example.test/mcp", nil)
	dup.Header.Add("Authorization", "Bearer "+f.token(nil, "rn:control"))
	dup.Header.Add("Authorization", "Bearer another")
	w := httptest.NewRecorder()
	protected.ServeHTTP(w, dup)
	if w.Code != 400 {
		t.Fatal("duplicate authorization not rejected")
	}
	w = httptest.NewRecorder()
	f.resource.Metadata().ServeHTTP(w, httptest.NewRequest("GET", f.resource.metadataURL, nil))
	var metadata map[string]any
	if json.Unmarshal(w.Body.Bytes(), &metadata) != nil || metadata["resource"] != f.resource.config.Resource {
		t.Fatalf("metadata: %s", w.Body.String())
	}
	if metadata["authorization_servers"].([]any)[0] != f.resource.config.Issuer || w.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatal("discovery mismatch")
	}
	for method, want := range map[string]int{"OPTIONS": 204, "POST": 405} {
		w = httptest.NewRecorder()
		f.resource.Metadata().ServeHTTP(w, httptest.NewRequest(method, f.resource.metadataURL, nil))
		if w.Code != want {
			t.Errorf("metadata %s=%d", method, w.Code)
		}
	}
}
func TestJWKSRotationOutageAndConcurrency(t *testing.T) {
	f := newOAuthFixture(t)
	raw := f.token(nil, "rn:control")
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := f.resource.Verify(context.Background(), raw, nil); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := f.fetches.Load(); n != 1 {
		t.Fatalf("concurrent key fetches=%d", n)
	}
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.keys = jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: pub, KeyID: "key-2", Use: "sig", Algorithm: "EdDSA"}}}
	f.mu.Unlock()
	claims := jwt.Claims{Issuer: f.resource.config.Issuer, Subject: "owner-1", Audience: jwt.Audience{f.resource.config.Resource}, Expiry: jwt.NewNumericDate(time.Now().Add(time.Minute))}
	rotated := signClaims(t, key, "key-2", claims, map[string]any{"scope": "rn:control"})
	// Advance the cache's throttle timestamp without making the test sleep.
	f.resource.mu.Lock()
	f.resource.attempted = time.Now().Add(-2 * time.Second)
	f.resource.mu.Unlock()
	if _, err = f.resource.Verify(context.Background(), rotated, nil); err != nil {
		t.Fatal("new signing key not refreshed", err)
	}
	if f.fetches.Load() != 2 {
		t.Fatal("rotation fetch missing")
	}
	if _, err = f.resource.Verify(context.Background(), raw, nil); !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatal("retired key still accepted")
	}
	f.mu.Lock()
	f.outage = true
	f.mu.Unlock()
	if _, err = f.resource.Verify(context.Background(), rotated, nil); err != nil {
		t.Fatal("valid bounded cache not used during outage", err)
	}
	f.resource.mu.Lock()
	f.resource.loaded = time.Now().Add(-6 * time.Minute)
	f.resource.attempted = time.Now().Add(-2 * time.Second)
	f.resource.mu.Unlock()
	if _, err = f.resource.Verify(context.Background(), rotated, nil); !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatal("stale key accepted indefinitely")
	}
}
func TestOAuthConfigurationValidation(t *testing.T) {
	f := newOAuthFixture(t)
	for name, change := range map[string]func(*OAuthConfig){
		"plain_resource": func(c *OAuthConfig) { c.Resource = "http://localhost/mcp" },
		"wrong_path":     func(c *OAuthConfig) { c.Resource = "https://example.test/other" },
		"resource_query": func(c *OAuthConfig) { c.Resource += "?token=x" },
		"issuer_http":    func(c *OAuthConfig) { c.Issuer = "http://example.test" },
		"jwks_userinfo":  func(c *OAuthConfig) { c.JWKSURL = "https://user:password@example.test/keys" },
		"missing_owner":  func(c *OAuthConfig) { c.Subject = "" },
		"missing_scope":  func(c *OAuthConfig) { c.Scopes = nil },
		"invalid_scope":  func(c *OAuthConfig) { c.Scopes = []string{"bad scope"} },
	} {
		t.Run(name, func(t *testing.T) {
			c := f.resource.config
			change(&c)
			if _, err := NewResourceServer(c, nil); err == nil {
				t.Fatal("accepted invalid config")
			}
		})
	}
}
func TestJWKSResponseBoundaries(t *testing.T) {
	f := newOAuthFixture(t)
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"private_key", 200, func() string {
			b, _ := json.Marshal(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: f.private, KeyID: "key-1"}}})
			return string(b)
		}()},
		{"oversized", 200, strings.Repeat("x", (1<<20)+1)},
		{"empty_keys", 200, `{"keys":[]}`},
		{"redirect", 302, `{}`},
		{"bad_json", 200, `not-json`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Location", f.server.URL+"/jwks")
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			c := f.resource.config
			c.JWKSURL = server.URL + "/jwks"
			s, err := NewResourceServer(c, server.Client())
			if err != nil {
				t.Fatal(err)
			}
			if _, err = s.Verify(context.Background(), f.token(nil, "rn:control"), nil); !errors.Is(err, auth.ErrInvalidToken) {
				t.Fatal("unsafe JWKS response accepted")
			}
		})
	}
}
