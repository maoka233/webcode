package oauthserver

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"webcode/internal/node"
	"webcode/internal/security"
	"webcode/internal/transport"
)

type bearerTransport struct {
	base  http.RoundTripper
	token string
}

func (t bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c := r.Clone(r.Context())
	c.Header = r.Header.Clone()
	c.Header.Set("Authorization", "Bearer "+t.token)
	return t.base.RoundTrip(c)
}

// Tokens are obtained through the actual consent/PKCE handlers and verified by
// the real MCP resource server, not by a permissive test middleware.
func TestOAuthTokenDrivesRealMCPAndRefresh(t *testing.T) {
	s := fixture(t)
	public, private, e := ed25519.GenerateKey(rand.Reader)
	if e != nil {
		t.Fatal(e)
	}
	signer, e := jose.NewSigner(jose.SigningKey{Algorithm: jose.EdDSA, Key: jose.JSONWebKey{Key: private, KeyID: "oauth-fixture"}}, (&jose.SignerOptions{}).WithType("at+jwt"))
	if e != nil {
		t.Fatal(e)
	}
	mint := func(issuer, resource, scope string, expiry time.Time) string {
		v, e := jwt.Signed(signer).Claims(jwt.Claims{Issuer: issuer, Subject: "owner", Audience: jwt.Audience{resource}, Expiry: jwt.NewNumericDate(expiry)}).Claims(map[string]any{"scope": scope}).Serialize()
		if e != nil {
			t.Fatal(e)
		}
		return v
	}
	s.cfg.Mint = func(scope string) (string, error) {
		return mint(testIssuer, testResource, scope, time.Now().Add(AccessTTL)), nil
	}
	set := jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: public, KeyID: "oauth-fixture", Algorithm: "EdDSA", Use: "sig"}}}
	keyServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { jsonReply(w, 200, set) }))
	defer keyServer.Close()
	rs, e := security.NewResourceServer(security.OAuthConfig{Issuer: testIssuer, Resource: testResource, JWKSURL: keyServer.URL + "/jwks", Subject: "owner", Scopes: []string{"rn:control"}}, keyServer.Client())
	if e != nil {
		t.Fatal(e)
	}
	root := t.TempDir()
	n, e := node.Open(node.Config{StateDir: filepath.Join(root, "state"), NodeID: "oauth-fixture", Root: root})
	if e != nil {
		t.Fatal(e)
	}
	defer n.Close()
	srv := httptest.NewTLSServer(rs.Protect(transport.Handler(n)))
	defer srv.Close()
	c := registered(t, s, "none")
	tok := object(t, tokenPost(s, c, codeValues(approved(t, s, c))), 200)
	for i := 0; i < 2; i++ {
		httpClient := *srv.Client()
		httpClient.Transport = bearerTransport{base: httpClient.Transport, token: tok["access_token"].(string)}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		client := mcp.NewClient(&mcp.Implementation{Name: "oauth-integration", Version: "1"}, nil)
		session, e := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp", HTTPClient: &httpClient, DisableStandaloneSSE: true, MaxRetries: -1}, nil)
		if e != nil {
			cancel()
			t.Fatal(e)
		}
		tools, e := session.ListTools(ctx, nil)
		if e != nil || len(tools.Tools) != 13 {
			session.Close()
			cancel()
			t.Fatal("OAuth MCP tool catalogue", e)
		}
		called, e := session.CallTool(ctx, &mcp.CallToolParams{Name: "context", Arguments: map[string]any{}})
		if e != nil || called.IsError {
			session.Close()
			cancel()
			t.Fatal("OAuth MCP context", e)
		}
		session.Close()
		cancel()
		tok = object(t, tokenPost(s, c, refreshValues(tok["refresh_token"].(string))), 200)
	}
	for _, tc := range []struct {
		issuer, resource, scope string
		expiry                  time.Time
	}{{testIssuer, testResource, "rn:control", time.Now().Add(-time.Minute)}, {"https://wrong.test", testResource, "rn:control", time.Now().Add(time.Hour)}, {testIssuer, "https://wrong.test/mcp", "rn:control", time.Now().Add(time.Hour)}, {testIssuer, testResource, "other", time.Now().Add(time.Hour)}} {
		req, _ := http.NewRequest("POST", srv.URL+"/mcp", strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+mint(tc.issuer, tc.resource, tc.scope, tc.expiry))
		res, e := srv.Client().Do(req)
		if e != nil {
			t.Fatal(e)
		}
		res.Body.Close()
		if res.StatusCode != 401 && res.StatusCode != 403 {
			t.Fatal("invalid JWT accepted", res.StatusCode)
		}
	}
}
func TestLegacySigningRouteRemainsClosedAndLocalHealthWorks(t *testing.T) {
	s := fixture(t)
	for _, method := range []string{"GET", "POST", "PUT"} {
		w := request(s, method, "/token", "{}", "application/json", nil, "", nil)
		if w.Code != 404 {
			t.Fatal("legacy anonymous route", method, w.Code)
		}
	}
	for _, path := range []string{"/healthz", "/oauth/authorize", "/.well-known/oauth-authorization-server"} {
		r := httptest.NewRequest("GET", "http://127.0.0.1:7363"+path, nil)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if path == "/healthz" && w.Code != 200 {
			t.Fatal("local health")
		}
		if path != "/healthz" && w.Code != 403 {
			t.Fatal("untrusted host")
		}
	}
}
func TestUntrustedNamesEscapedAndFailedLoginBounded(t *testing.T) {
	s := fixture(t)
	c := object(t, request(s, "POST", "/oauth/register", pack(map[string]any{"client_name": "<script>alert(1)</script>", "redirect_uris": []string{redirectURI}, "token_endpoint_auth_method": "none"}), "application/json", nil, "", nil), 201)
	w := request(s, "GET", "/oauth/authorize?"+queryFor(c).Encode(), "", "", nil, "", nil)
	if strings.Contains(w.Body.String(), "<script>") {
		t.Fatal("client label XSS")
	}
	v, cookies := loginPage(t, s, c)
	v.Set("password", "wrong")
	for i := 0; i < 5; i++ {
		w = request(s, "POST", "/oauth/authorize", v.Encode(), "application/x-www-form-urlencoded", cookies, testIssuer, nil)
		if w.Code != 401 {
			t.Fatal(w.Code)
		}
	}
	v.Set("password", testPassword)
	errCode(t, request(s, "POST", "/oauth/authorize", v.Encode(), "application/x-www-form-urlencoded", cookies, testIssuer, nil), 400, "invalid_request")
}
func TestRegistrationValidationAndBounds(t *testing.T) {
	for _, body := range []string{`{}`, `{"redirect_uris":["https://evil.test/cb"]}`, `{"redirect_uris":["https://chatgpt.com/connector_platform_oauth_redirect"],"grant_types":["client_credentials"]}`, `{"redirect_uris":["https://chatgpt.com/connector_platform_oauth_redirect"],"token_endpoint_auth_method":"private_key_jwt"}`, `{"redirect_uris":["https://chatgpt.com/connector_platform_oauth_redirect"],"response_types":["token"]}`, `{"redirect_uris":["https://chatgpt.com/connector_platform_oauth_redirect"],"scope":"admin"}`} {
		s := fixture(t)
		w := request(s, "POST", "/oauth/register", body, "application/json", nil, "", nil)
		if w.Code != 400 {
			t.Fatal("invalid registration accepted")
		}
	}
	s := fixture(t)
	tx, e := s.db.Begin()
	if e != nil {
		t.Fatal(e)
	}
	for i := 0; i < 1024; i++ {
		_, e = tx.Exec("INSERT INTO clients(id,data) VALUES(?,?)", string(rune(i+1000)), "{}")
		if e != nil {
			t.Fatal(e)
		}
	}
	if e = tx.Commit(); e != nil {
		t.Fatal(e)
	}
	w := request(s, "POST", "/oauth/register", pack(map[string]any{"redirect_uris": []string{redirectURI}}), "application/json", nil, "", nil)
	errCode(t, w, 503, "temporarily_unavailable")
}
func TestRefreshResourceAndClientBinding(t *testing.T) {
	s := fixture(t)
	c := registered(t, s, "none")
	tok := object(t, tokenPost(s, c, codeValues(approved(t, s, c))), 200)
	raw := tok["refresh_token"].(string)
	other := registered(t, s, "none")
	errCode(t, tokenPost(s, other, refreshValues(raw)), 400, "invalid_grant")
	wrong := refreshValues(raw)
	wrong.Set("resource", "https://wrong.test/mcp")
	errCode(t, tokenPost(s, c, wrong), 400, "invalid_target")
	wrong = refreshValues(raw)
	wrong.Set("scope", "admin")
	errCode(t, tokenPost(s, c, wrong), 400, "invalid_scope")
	object(t, tokenPost(s, c, refreshValues(raw)), 200)
}
func TestGrantAndClientSecretsNotReturnedInErrors(t *testing.T) {
	s := fixture(t)
	c := registered(t, s, "client_secret_post")
	code := approved(t, s, c)
	v := codeValues(code)
	v.Set("code_verifier", "nope")
	w := tokenPost(s, c, v)
	for _, value := range []string{code, c["client_secret"].(string), testPassword} {
		if strings.Contains(w.Body.String(), value) {
			t.Fatal("error exposed credential")
		}
	}
	var j map[string]any
	json.Unmarshal(w.Body.Bytes(), &j)
	if len(j) != 1 || j["error"] != "invalid_grant" {
		t.Fatal("unexpected error detail")
	}
}
func TestSuccessfulConsentCannotBeReplayed(t *testing.T) {
	s := fixture(t)
	c := registered(t, s, "none")
	v, cookies := loginPage(t, s, c)
	w := request(s, "POST", "/oauth/authorize", v.Encode(), "application/x-www-form-urlencoded", cookies, testIssuer, nil)
	if w.Code != 303 {
		t.Fatal(w.Code)
	}
	errCode(t, request(s, "POST", "/oauth/authorize", v.Encode(), "application/x-www-form-urlencoded", cookies, testIssuer, nil), 400, "invalid_request")
}
func TestMissingResourceUsesOnlyConfiguredAudience(t *testing.T) {
	s := fixture(t)
	c := registered(t, s, "none")
	q := queryFor(c)
	q.Del("resource")
	w := request(s, "GET", "/oauth/authorize?"+q.Encode(), "", "", nil, "", nil)
	v := url.Values{"transaction": {hidden(t, w.Body.String(), "transaction")}, "csrf": {hidden(t, w.Body.String(), "csrf")}, "password": {testPassword}, "consent": {"yes"}, "decision": {"approve"}}
	w = request(s, "POST", "/oauth/authorize", v.Encode(), "application/x-www-form-urlencoded", w.Result().Cookies(), testIssuer, nil)
	u, _ := url.Parse(w.Header().Get("Location"))
	v = codeValues(u.Query().Get("code"))
	v.Del("resource")
	object(t, tokenPost(s, c, v), 200)
}
