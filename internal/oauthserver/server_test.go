package oauthserver

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
)

const testIssuer = "https://issuer.example.test"
const testResource = "https://webcode.example.test/mcp"
const redirectURI = "https://chatgpt.com/connector_platform_oauth_redirect"
const testPassword = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const verifier = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

func fixture(t *testing.T) *Server {
	t.Helper()
	// TempDir's child permissions depend on the process umask. Let Open create
	// its own private child instead of assuming the test runner uses umask 077.
	directory := filepath.Join(t.TempDir(), "oauth")
	s, e := Open(Config{Directory: directory, Issuer: testIssuer, Resource: testResource, OwnerSecret: []byte(testPassword), JWKS: map[string]any{"keys": []any{}}, Mint: func(scope string) (string, error) { return "signed-fixture-token", nil }})
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { s.Close() })
	return s
}
func request(s *Server, method, path, body, content string, cookies []*http.Cookie, origin string, basic []string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, testIssuer+path, strings.NewReader(body))
	if content != "" {
		r.Header.Set("Content-Type", content)
	}
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	for _, c := range cookies {
		r.AddCookie(c)
	}
	if len(basic) == 2 {
		r.SetBasicAuth(basic[0], basic[1])
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}
func object(t *testing.T, w *httptest.ResponseRecorder, status int) map[string]any {
	t.Helper()
	if w.Code != status {
		t.Fatalf("want status %d got %d body=%s", status, w.Code, w.Body.String())
	}
	var v map[string]any
	if json.Unmarshal(w.Body.Bytes(), &v) != nil {
		t.Fatalf("not JSON %s", w.Body.String())
	}
	return v
}
func registered(t *testing.T, s *Server, method string) map[string]any {
	t.Helper()
	return object(t, request(s, "POST", "/oauth/register", pack(map[string]any{"client_name": "ChatGPT test", "redirect_uris": []string{redirectURI}, "token_endpoint_auth_method": method}), "application/json", nil, "", nil), 201)
}
func queryFor(c map[string]any) url.Values {
	b := sha256.Sum256([]byte(verifier))
	return url.Values{"client_id": {c["client_id"].(string)}, "redirect_uri": {redirectURI}, "response_type": {"code"}, "state": {"test-client-state"}, "scope": {"rn:control offline_access"}, "resource": {testResource}, "code_challenge": {base64.RawURLEncoding.EncodeToString(b[:])}, "code_challenge_method": {"S256"}}
}
func hidden(t *testing.T, body, name string) string {
	t.Helper()
	rx := regexp.MustCompile(`name="` + name + `" value="([^"]+)"`)
	m := rx.FindStringSubmatch(body)
	if len(m) != 2 {
		t.Fatalf("hidden %s missing", name)
	}
	return html.UnescapeString(m[1])
}
func loginPage(t *testing.T, s *Server, c map[string]any) (url.Values, []*http.Cookie) {
	t.Helper()
	w := request(s, "GET", "/oauth/authorize?"+queryFor(c).Encode(), "", "", nil, "", nil)
	if w.Code != 200 {
		t.Fatalf("login page %d %s", w.Code, w.Body.String())
	}
	cookies := w.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].Secure || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteLaxMode || cookies[0].Path != "/" {
		t.Fatal("insecure CSRF cookie")
	}
	if !strings.Contains(w.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Fatal("missing frame protection")
	}
	if strings.Contains(w.Body.String(), testPassword) {
		t.Fatal("password echoed")
	}
	return url.Values{"transaction": {hidden(t, w.Body.String(), "transaction")}, "csrf": {hidden(t, w.Body.String(), "csrf")}, "password": {testPassword}, "consent": {"yes"}, "decision": {"approve"}}, cookies
}
func approved(t *testing.T, s *Server, c map[string]any) string {
	t.Helper()
	v, cookies := loginPage(t, s, c)
	w := request(s, "POST", "/oauth/authorize", v.Encode(), "application/x-www-form-urlencoded", cookies, testIssuer, nil)
	if w.Code != 303 {
		t.Fatalf("consent %d %s", w.Code, w.Body.String())
	}
	u, e := url.Parse(w.Header().Get("Location"))
	if e != nil {
		t.Fatal(e)
	}
	if u.Scheme+"://"+u.Host+u.Path != redirectURI || u.Query().Get("state") != "test-client-state" || u.Query().Get("iss") != testIssuer || !tokenPattern.MatchString(u.Query().Get("code")) {
		t.Fatal("bad callback")
	}
	return u.Query().Get("code")
}
func tokenPost(s *Server, c map[string]any, v url.Values) *httptest.ResponseRecorder {
	v.Set("client_id", c["client_id"].(string))
	var basic []string
	switch c["token_endpoint_auth_method"] {
	case "client_secret_post":
		v.Set("client_secret", c["client_secret"].(string))
	case "client_secret_basic":
		basic = []string{c["client_id"].(string), c["client_secret"].(string)}
	}
	return request(s, "POST", "/oauth/token", v.Encode(), "application/x-www-form-urlencoded", nil, "", basic)
}
func codeValues(code string) url.Values {
	return url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {redirectURI}, "code_verifier": {verifier}, "resource": {testResource}}
}
func refreshValues(token string) url.Values {
	return url.Values{"grant_type": {"refresh_token"}, "refresh_token": {token}, "resource": {testResource}}
}
func errCode(t *testing.T, w *httptest.ResponseRecorder, status int, want string) {
	t.Helper()
	if v := object(t, w, status); v["error"] != want {
		t.Fatalf("wanted %s got %v", want, v)
	}
}

func TestConsentAllowsMissingOrNullOrigin(t *testing.T) {
	for _, origin := range []string{"", "null"} {
		t.Run(origin+"-origin", func(t *testing.T) {
			s := fixture(t)
			c := registered(t, s, "none")
			v, cookies := loginPage(t, s, c)
			w := request(s, "POST", "/oauth/authorize", v.Encode(), "application/x-www-form-urlencoded", cookies, origin, nil)
			if w.Code != 303 {
				t.Fatalf("consent %d %s", w.Code, w.Body.String())
			}
		})
	}
}
func TestFullAuthorizationCodeRefreshAndRevocation(t *testing.T) {
	for _, method := range []string{"none", "client_secret_post", "client_secret_basic"} {
		t.Run(method, func(t *testing.T) {
			s := fixture(t)
			c := registered(t, s, method)
			code := approved(t, s, c)
			tok := object(t, tokenPost(s, c, codeValues(code)), 200)
			refresh := tok["refresh_token"].(string)
			if tok["expires_in"] != float64(600) || tok["scope"] != "rn:control offline_access" || tok["token_type"] != "Bearer" {
				t.Fatal("bad token response", tok)
			}
			next := object(t, tokenPost(s, c, refreshValues(refresh)), 200)
			if next["refresh_token"] == refresh {
				t.Fatal("refresh not rotated")
			}
			errCode(t, tokenPost(s, c, refreshValues(refresh)), 400, "invalid_grant")
			errCode(t, tokenPost(s, c, refreshValues(next["refresh_token"].(string))), 400, "invalid_grant")
		})
	}
}
func TestDiscoveryAndAnonymousTokenRejection(t *testing.T) {
	s := fixture(t)
	v := object(t, request(s, "GET", "/.well-known/oauth-authorization-server", "", "", nil, "", nil), 200)
	for _, k := range []string{"authorization_endpoint", "token_endpoint", "registration_endpoint", "code_challenge_methods_supported", "scopes_supported"} {
		if v[k] == nil {
			t.Fatal("missing discovery", k)
		}
	}
	if v["issuer"] != testIssuer || v["authorization_response_iss_parameter_supported"] != true || v["client_id_metadata_document_supported"] == true {
		t.Fatal("incorrect discovery")
	}
	for _, p := range []string{"/token", "/authorize", "/.well-known/openid-configuration"} {
		if w := request(s, "GET", p, "", "", nil, "", nil); w.Code != 404 {
			t.Fatal("unsupported endpoint advertised", p, w.Code)
		}
	}
	for _, grant := range []string{"client_credentials", "password", "urn:ietf:params:oauth:grant-type:jwt-bearer", ""} {
		v := url.Values{"grant_type": {grant}}
		errCode(t, request(s, "POST", "/oauth/token", v.Encode(), "application/x-www-form-urlencoded", nil, "", nil), 400, "unsupported_grant_type")
	}
	for _, mode := range []string{"authorization_code", "refresh_token"} {
		errCode(t, request(s, "POST", "/oauth/token", "grant_type="+mode, "application/x-www-form-urlencoded", nil, "", nil), 401, "invalid_client")
	}
}
func TestRedirectAllowlistAndExactBinding(t *testing.T) {
	for _, raw := range []string{"https://evil.test/cb", "https://chatgpt.com.evil.test/connector_platform_oauth_redirect", "http://chatgpt.com/connector_platform_oauth_redirect", "https://chatgpt.com:443/connector_platform_oauth_redirect", "https://chatgpt.com@evil.test/connector_platform_oauth_redirect", "https://chatgpt.com/connector/oauth/abc?next=https://evil.test", "https://chatgpt.com/connector/oauth/abc#x", "https://chatgpt.com/connector/oauth/a/../b", "https://chatgpt.com/%63onnector_platform_oauth_redirect", "https://chatgpt.com/connector/oauth/"} {
		t.Run(raw, func(t *testing.T) {
			if permittedRedirect(raw) {
				t.Fatal("unsafe redirect accepted")
			}
		})
	}
	for _, raw := range []string{redirectURI, "https://chatgpt.com/connector/oauth/callback_123-xyz"} {
		if !permittedRedirect(raw) {
			t.Fatal("valid callback rejected")
		}
	}
	s := fixture(t)
	c := registered(t, s, "none")
	q := queryFor(c)
	q.Set("redirect_uri", "https://chatgpt.com/connector/oauth/another-app")
	w := request(s, "GET", "/oauth/authorize?"+q.Encode(), "", "", nil, "", nil)
	errCode(t, w, 400, "invalid_redirect_uri")
	if w.Header().Get("Location") != "" {
		t.Fatal("redirected untrusted URI")
	}
}
func TestAuthorizationValidation(t *testing.T) {
	for _, tc := range []struct{ k, v, code string }{{"code_challenge_method", "plain", "invalid_request"}, {"code_challenge", "short", "invalid_request"}, {"resource", "https://evil.test/mcp", "invalid_target"}, {"scope", "rn:admin", "invalid_scope"}, {"response_type", "token", "unsupported_response_type"}, {"response_mode", "fragment", "invalid_request"}, {"state", "", "invalid_request"}, {"request_uri", "https://evil.test/request", "invalid_request"}} {
		t.Run(tc.k, func(t *testing.T) {
			s := fixture(t)
			c := registered(t, s, "none")
			q := queryFor(c)
			q.Set(tc.k, tc.v)
			w := request(s, "GET", "/oauth/authorize?"+q.Encode(), "", "", nil, "", nil)
			if w.Code != 303 {
				t.Fatal(w.Code)
			}
			u, _ := url.Parse(w.Header().Get("Location"))
			if u.Query().Get("error") != tc.code || u.Query().Get("iss") != testIssuer {
				t.Fatal("bad error response")
			}
		})
	}
}
func TestConsentRequiresPasswordCSRFOriginAndExplicitApproval(t *testing.T) {
	for _, mode := range []string{"password", "csrf", "cookie", "origin", "consent", "decision"} {
		t.Run(mode, func(t *testing.T) {
			s := fixture(t)
			c := registered(t, s, "none")
			v, cookies := loginPage(t, s, c)
			origin := testIssuer
			want := 400
			switch mode {
			case "password":
				v.Set("password", "wrong")
				want = 401
			case "csrf":
				v.Set("csrf", "wrong")
				want = 403
			case "cookie":
				cookies = nil
				want = 403
			case "origin":
				origin = "https://evil.test"
				want = 403
			case "consent":
				v.Del("consent")
			case "decision":
				v.Del("decision")
			}
			w := request(s, "POST", "/oauth/authorize", v.Encode(), "application/x-www-form-urlencoded", cookies, origin, nil)
			if w.Code != want || w.Header().Get("Location") != "" {
				t.Fatal("invalid consent accepted", w.Code)
			}
			var count int
			s.db.QueryRow("SELECT COUNT(*) FROM codes").Scan(&count)
			if count != 0 {
				t.Fatal("code issued before consent")
			}
		})
	}
}
func TestDenialAndConsentSingleUse(t *testing.T) {
	s := fixture(t)
	c := registered(t, s, "none")
	v, cookies := loginPage(t, s, c)
	v.Set("decision", "deny")
	v.Del("password")
	v.Del("consent")
	w := request(s, "POST", "/oauth/authorize", v.Encode(), "application/x-www-form-urlencoded", cookies, testIssuer, nil)
	u, _ := url.Parse(w.Header().Get("Location"))
	if w.Code != 303 || u.Query().Get("error") != "access_denied" || u.Query().Get("iss") != testIssuer {
		t.Fatal("denial invalid")
	}
	v.Set("decision", "approve")
	v.Set("password", testPassword)
	v.Set("consent", "yes")
	errCode(t, request(s, "POST", "/oauth/authorize", v.Encode(), "application/x-www-form-urlencoded", cookies, testIssuer, nil), 400, "invalid_request")
}
func TestCodeBindingAndSingleUse(t *testing.T) {
	for _, mode := range []string{"verifier", "redirect", "client", "resource", "scope"} {
		t.Run(mode, func(t *testing.T) {
			s := fixture(t)
			c := registered(t, s, "none")
			code := approved(t, s, c)
			v := codeValues(code)
			expected := "invalid_grant"
			attempt := c
			switch mode {
			case "verifier":
				v.Set("code_verifier", strings.Repeat("c", 43))
			case "redirect":
				v.Set("redirect_uri", redirectURI+"/")
			case "client":
				attempt = registered(t, s, "none")
			case "resource":
				v.Set("resource", "https://evil.test/mcp")
				expected = "invalid_target"
			case "scope":
				v.Set("scope", "admin")
				expected = "invalid_scope"
			}
			errCode(t, tokenPost(s, attempt, v), 400, expected)
			tok := object(t, tokenPost(s, c, codeValues(code)), 200)
			errCode(t, tokenPost(s, c, codeValues(code)), 400, "invalid_grant")
			errCode(t, tokenPost(s, c, refreshValues(tok["refresh_token"].(string))), 400, "invalid_grant")
		})
	}
}
func TestClientSecretMethodBinding(t *testing.T) {
	for _, method := range []string{"client_secret_post", "client_secret_basic"} {
		t.Run(method, func(t *testing.T) {
			s := fixture(t)
			c := registered(t, s, method)
			code := approved(t, s, c)
			v := codeValues(code)
			v.Set("client_id", c["client_id"].(string))
			errCode(t, request(s, "POST", "/oauth/token", v.Encode(), "application/x-www-form-urlencoded", nil, "", nil), 401, "invalid_client")
			v.Set("client_secret", "wrong")
			errCode(t, request(s, "POST", "/oauth/token", v.Encode(), "application/x-www-form-urlencoded", nil, "", nil), 401, "invalid_client")
			object(t, tokenPost(s, c, codeValues(code)), 200)
		})
	}
}
func TestRefreshRevocation(t *testing.T) {
	s := fixture(t)
	c := registered(t, s, "none")
	tok := object(t, tokenPost(s, c, codeValues(approved(t, s, c))), 200)
	v := url.Values{"client_id": {c["client_id"].(string)}, "token": {tok["refresh_token"].(string)}}
	object(t, request(s, "POST", "/oauth/revoke", v.Encode(), "application/x-www-form-urlencoded", nil, "", nil), 200)
	errCode(t, tokenPost(s, c, refreshValues(tok["refresh_token"].(string))), 400, "invalid_grant")
}
func TestCodeAndRefreshSurviveRestart(t *testing.T) {
	s := fixture(t)
	c := registered(t, s, "none")
	code := approved(t, s, c)
	cfg := s.cfg
	cfg.OwnerSecret = []byte(testPassword)
	s.Close()
	next, e := Open(cfg)
	if e != nil {
		t.Fatal(e)
	}
	defer next.Close()
	tok := object(t, tokenPost(next, c, codeValues(code)), 200)
	next.Close()
	last, e := Open(cfg)
	if e != nil {
		t.Fatal(e)
	}
	defer last.Close()
	object(t, tokenPost(last, c, refreshValues(tok["refresh_token"].(string))), 200)
}
func TestExpiredTransactionsCodesAndRefresh(t *testing.T) {
	s := fixture(t)
	c := registered(t, s, "none")
	v, cookies := loginPage(t, s, c)
	s.db.Exec("UPDATE pending SET expires=0")
	errCode(t, request(s, "POST", "/oauth/authorize", v.Encode(), "application/x-www-form-urlencoded", cookies, testIssuer, nil), 400, "invalid_request")
	code := approved(t, s, c)
	s.db.Exec("UPDATE codes SET expires=0")
	errCode(t, tokenPost(s, c, codeValues(code)), 400, "invalid_grant")
	tok := object(t, tokenPost(s, c, codeValues(approved(t, s, c))), 200)
	s.db.Exec("UPDATE refresh_tokens SET expires=0")
	errCode(t, tokenPost(s, c, refreshValues(tok["refresh_token"].(string))), 400, "invalid_grant")
}
func TestConcurrentCodeExchangeOnlyOneSucceeds(t *testing.T) {
	s := fixture(t)
	c := registered(t, s, "none")
	code := approved(t, s, c)
	var wg sync.WaitGroup
	status := make(chan int, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); status <- tokenPost(s, c, codeValues(code)).Code }()
	}
	wg.Wait()
	close(status)
	success := 0
	for v := range status {
		if v == 200 {
			success++
		} else if v != 400 {
			t.Fatal("unexpected", v)
		}
	}
	if success != 1 {
		t.Fatal("duplicate exchange", success)
	}
}
func TestOwnerFileAndStateBinding(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "oauth")
	p, e := InitOwner(dir)
	if e != nil {
		t.Fatal(e)
	}
	secret, e := ReadOwner(dir)
	if e != nil || len(secret) != 43 {
		t.Fatal("missing owner")
	}
	before, _ := os.ReadFile(p)
	if _, e = InitOwner(dir); e != nil {
		t.Fatal(e)
	}
	after, _ := os.ReadFile(p)
	if string(before) != string(after) {
		t.Fatal("overwrote credential")
	}
	st, _ := os.Stat(p)
	if st.Mode().Perm() != 0600 {
		t.Fatal("bad permissions")
	}
	s := fixture(t)
	cfg := s.cfg
	cfg.OwnerSecret = []byte(testPassword)
	cfg.Issuer = "https://another.example.test"
	if other, e := Open(cfg); e == nil {
		other.Close()
		t.Fatal("retargeted state")
	}
	os.Chmod(p, 0644)
	if _, e = ReadOwner(dir); e == nil {
		t.Fatal("accepted public credential")
	}
}
func TestRequestLimitsAndNoOpenIDClaims(t *testing.T) {
	s := fixture(t)
	r := httptest.NewRequest("GET", "https://evil.test/.well-known/oauth-authorization-server", nil)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatal("host check")
	}
	errCode(t, request(s, "POST", "/oauth/token", "grant_type=authorization_code&grant_type=password", "application/x-www-form-urlencoded", nil, "", nil), 400, "invalid_request")
	errCode(t, request(s, "POST", "/oauth/register", strings.Repeat("x", 17000), "application/json", nil, "", nil), 400, "invalid_client_metadata")
	c := registered(t, s, "none")
	q := queryFor(c)
	q.Set("scope", "openid email")
	w = request(s, "GET", "/oauth/authorize?"+q.Encode(), "", "", nil, "", nil)
	u, _ := url.Parse(w.Header().Get("Location"))
	if u.Query().Get("error") != "invalid_scope" {
		t.Fatal("falsely supporting OIDC")
	}
	for i := 0; i < 30; i++ {
		request(s, "POST", "/oauth/register", "{}", "application/json", nil, "", nil)
	}
	w = request(s, "POST", "/oauth/register", "{}", "application/json", nil, "", nil)
	if w.Code != 429 {
		t.Fatal("missing rate limit", w.Code)
	}
}
func TestScopeWithoutOfflineDoesNotIssueRefresh(t *testing.T) {
	s := fixture(t)
	c := registered(t, s, "none")
	q := queryFor(c)
	q.Set("scope", "rn:control")
	w := request(s, "GET", "/oauth/authorize?"+q.Encode(), "", "", nil, "", nil)
	v := url.Values{"transaction": {hidden(t, w.Body.String(), "transaction")}, "csrf": {hidden(t, w.Body.String(), "csrf")}, "password": {testPassword}, "consent": {"yes"}, "decision": {"approve"}}
	w = request(s, "POST", "/oauth/authorize", v.Encode(), "application/x-www-form-urlencoded", w.Result().Cookies(), testIssuer, nil)
	u, _ := url.Parse(w.Header().Get("Location"))
	tok := object(t, tokenPost(s, c, codeValues(u.Query().Get("code"))), 200)
	if tok["refresh_token"] != nil {
		t.Fatal("offline access granted without scope")
	}
}
func TestJournalDoesNotStoreRawTokensOrPassword(t *testing.T) {
	s := fixture(t)
	c := registered(t, s, "client_secret_post")
	code := approved(t, s, c)
	tok := object(t, tokenPost(s, c, codeValues(code)), 200)
	for _, table := range []string{"codes", "refresh_tokens", "clients"} {
		rows, e := s.db.Query("SELECT data FROM " + table)
		if e != nil {
			t.Fatal(e)
		}
		for rows.Next() {
			var data string
			rows.Scan(&data)
			for _, secret := range []string{testPassword, code, tok["refresh_token"].(string), c["client_secret"].(string)} {
				if strings.Contains(data, secret) {
					t.Fatal("plaintext secret stored", table)
				}
			}
		}
		rows.Close()
	}
}
func TestSignerFailureDoesNotConsumeCode(t *testing.T) {
	s := fixture(t)
	c := registered(t, s, "none")
	code := approved(t, s, c)
	mint := s.cfg.Mint
	s.cfg.Mint = func(string) (string, error) { return "", fmt.Errorf("unavailable") }
	errCode(t, tokenPost(s, c, codeValues(code)), 500, "server_error")
	s.cfg.Mint = mint
	object(t, tokenPost(s, c, codeValues(code)), 200)
}
