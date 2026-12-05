// Package oauthserver implements a single-owner authorization-code/PKCE service.
// It does not expose password or client-credentials grants. The owner signs in
// and consents in a browser; MCP resource authorization remains in security.
package oauthserver

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"webcode/internal/sqlitedsn"

	_ "modernc.org/sqlite"
)

const AccessTTL = 10 * time.Minute
const RefreshTTL = 30 * 24 * time.Hour
const cookieName = "__Host-webcode-oauth"

var tokenPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
var verifierPattern = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)
var callbackPattern = regexp.MustCompile(`^/connector/oauth/[A-Za-z0-9_-]{1,128}$`)

type Config struct {
	Directory, Issuer, Resource string
	OwnerSecret                 []byte
	JWKS                        any
	Mint                        func(scope string) (string, error)
}
type bucket struct {
	minute int64
	count  int
}
type Server struct {
	cfg       Config
	db        *sql.DB
	ownerHash string
	host      string
	mux       *http.ServeMux
	mu        sync.Mutex
	rateMu    sync.Mutex
	rates     map[string]bucket
	now       func() time.Time
}

const schema = `
CREATE TABLE IF NOT EXISTS config (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS clients (id TEXT PRIMARY KEY, data TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS pending (id TEXT PRIMARY KEY, data TEXT NOT NULL, expires INTEGER NOT NULL, attempts INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS codes (hash TEXT PRIMARY KEY, data TEXT NOT NULL, expires INTEGER NOT NULL, used INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS families (id TEXT PRIMARY KEY, expires INTEGER NOT NULL, revoked INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS refresh_tokens (hash TEXT PRIMARY KEY, data TEXT NOT NULL, expires INTEGER NOT NULL, used INTEGER NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS refresh_expiry ON refresh_tokens(expires);
`

func randomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
func digest(s string) string { b := sha256.Sum256([]byte(s)); return hex.EncodeToString(b[:]) }
func equal(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }
func pack(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func privateDirectory(path string) error {
	if !filepath.IsAbs(path) {
		return errors.New("absolute private state directory required")
	}
	if err := os.MkdirAll(path, 0700); err != nil {
		return err
	}
	st, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !st.IsDir() || st.Mode()&os.ModeSymlink != 0 || st.Mode().Perm()&0077 != 0 {
		return errors.New("OAuth state directory must be a real directory with mode 0700")
	}
	return nil
}
func OwnerPath(directory string) string { return filepath.Join(directory, "owner-password.txt") }

// InitOwner creates a cryptographically random owner login secret, never prints
// it, and never replaces an existing credential. Run locally, not over HTTP.
func InitOwner(directory string) (string, error) {
	if err := privateDirectory(directory); err != nil {
		return "", err
	}
	path := OwnerPath(directory)
	if _, err := os.Lstat(path); err == nil {
		_, err = ReadOwner(directory)
		return path, err
	} else if !os.IsNotExist(err) {
		return "", err
	}
	secret, err := randomToken()
	if err != nil {
		return "", err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", err
	}
	_, err = io.WriteString(f, secret+"\n")
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	return path, err
}
func ReadOwner(directory string) ([]byte, error) {
	path := OwnerPath(directory)
	st, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 || st.Size() > 256 {
		return nil, errors.New("invalid private owner credential file")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	s := strings.TrimSpace(string(b))
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(raw) != 32 || !tokenPattern.MatchString(s) {
		return nil, errors.New("owner credential must be the locally generated 256-bit secret")
	}
	return []byte(s), nil
}
func Open(c Config) (*Server, error) {
	issuer, err := url.Parse(c.Issuer)
	if err != nil || issuer.Scheme != "https" || issuer.Host == "" || issuer.User != nil || issuer.Path != "" || issuer.RawQuery != "" || issuer.Fragment != "" {
		return nil, errors.New("canonical HTTPS issuer origin required")
	}
	resource, err := url.Parse(c.Resource)
	if err != nil || resource.Scheme != "https" || resource.Host == "" || resource.User != nil || resource.Path != "/mcp" || resource.RawPath != "" || resource.RawQuery != "" || resource.Fragment != "" {
		return nil, errors.New("canonical HTTPS MCP resource required")
	}
	if !tokenPattern.Match(c.OwnerSecret) || c.Mint == nil || c.JWKS == nil {
		return nil, errors.New("owner credential, signer and public JWKS required")
	}
	if err = privateDirectory(c.Directory); err != nil {
		return nil, err
	}
	path := filepath.Join(c.Directory, "state.db")
	if st, e := os.Lstat(path); e == nil && (!st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0) {
		return nil, errors.New("OAuth database must be private regular file")
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return nil, err
	}
	f.Close()
	dsn := sqlitedsn.File(path, "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_txlock=immediate")
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	fail := func(e error) (*Server, error) { db.Close(); return nil, e }
	if _, err = db.Exec(schema); err != nil {
		return fail(err)
	}
	binding := c.Issuer + "\n" + c.Resource
	if _, err = db.Exec("INSERT OR IGNORE INTO config(key,value) VALUES('binding',?)", binding); err != nil {
		return fail(err)
	}
	var stored string
	if err = db.QueryRow("SELECT value FROM config WHERE key='binding'").Scan(&stored); err != nil {
		return fail(err)
	}
	if stored != binding {
		return fail(errors.New("OAuth state belongs to a different issuer/resource"))
	}
	s := &Server{cfg: c, db: db, ownerHash: digest(string(c.OwnerSecret)), host: issuer.Host, mux: http.NewServeMux(), rates: map[string]bucket{}, now: time.Now}
	s.cfg.OwnerSecret = nil
	s.mux.HandleFunc("GET /.well-known/oauth-authorization-server", s.metadata)
	s.mux.HandleFunc("GET /jwks", func(w http.ResponseWriter, r *http.Request) { jsonReply(w, 200, c.JWKS) })
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		jsonReply(w, 200, map[string]any{"status": "ok", "role": "authorization_server", "oauth_authorization_code": true})
	})
	s.mux.HandleFunc("POST /oauth/register", s.register)
	s.mux.HandleFunc("GET /oauth/authorize", s.authorize)
	s.mux.HandleFunc("POST /oauth/authorize", s.consent)
	s.mux.HandleFunc("POST /oauth/token", s.token)
	s.mux.HandleFunc("POST /oauth/revoke", s.revoke)
	s.mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	s.mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		http.Error(w, "Webcode authorization server. Start linking from your MCP client.", 200)
	})
	return s, nil
}
func (s *Server) Close() error { return s.db.Close() }
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self' https://chatgpt.com; frame-ancestors 'none'; base-uri 'none'")
	host, _, _ := net.SplitHostPort(r.Host)
	localHealth := r.URL.Path == "/healthz" && net.ParseIP(host) != nil && net.ParseIP(host).IsLoopback()
	if r.Host != s.host && !localHealth {
		http.Error(w, "Unrecognized authorization host", 403)
		return
	}
	if len(r.RequestURI) > 8192 {
		oauthError(w, 400, "invalid_request")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16384)
	s.mux.ServeHTTP(w, r)
}
func (s *Server) metadata(w http.ResponseWriter, r *http.Request) {
	jsonReply(w, 200, map[string]any{
		"issuer": s.cfg.Issuer, "jwks_uri": s.cfg.Issuer + "/jwks",
		"authorization_endpoint": s.cfg.Issuer + "/oauth/authorize", "token_endpoint": s.cfg.Issuer + "/oauth/token",
		"registration_endpoint": s.cfg.Issuer + "/oauth/register", "revocation_endpoint": s.cfg.Issuer + "/oauth/revoke",
		"response_types_supported": []string{"code"}, "response_modes_supported": []string{"query"},
		"grant_types_supported":            []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported": []string{"S256"}, "scopes_supported": []string{"rn:control", "offline_access"},
		"token_endpoint_auth_methods_supported":          []string{"none", "client_secret_basic", "client_secret_post"},
		"revocation_endpoint_auth_methods_supported":     []string{"none", "client_secret_basic", "client_secret_post"},
		"authorization_response_iss_parameter_supported": true,
	})
}
func jsonReply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func oauthError(w http.ResponseWriter, status int, code string) {
	jsonReply(w, status, map[string]string{"error": code})
}
func (s *Server) allow(w http.ResponseWriter, kind string, max int) bool {
	s.rateMu.Lock()
	defer s.rateMu.Unlock()
	b := s.rates[kind]
	m := s.now().Unix() / 60
	if b.minute != m {
		b = bucket{minute: m}
	}
	b.count++
	s.rates[kind] = b
	if b.count > max {
		w.Header().Set("Retry-After", "60")
		oauthError(w, 429, "temporarily_unavailable")
		return false
	}
	return true
}
func unique(v url.Values) bool {
	for _, a := range v {
		if len(a) != 1 {
			return false
		}
	}
	return true
}
func form(r *http.Request) (url.Values, error) {
	t, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || t != "application/x-www-form-urlencoded" || r.URL.RawQuery != "" {
		return nil, errors.New("form required")
	}
	if err = r.ParseForm(); err != nil {
		return nil, err
	}
	if !unique(r.PostForm) {
		// Password managers inject a second password control; keep the first value.
		if len(r.PostForm["password"]) > 1 {
			r.PostForm["password"] = r.PostForm["password"][:1]
		}
		if !unique(r.PostForm) {
			return nil, errors.New("duplicate parameters")
		}
	}
	return r.PostForm, nil
}
func canonicalScope(raw string) (string, bool) {
	if raw == "" {
		return "rn:control offline_access", true
	}
	control, offline := false, false
	for _, v := range strings.Fields(raw) {
		switch v {
		case "rn:control":
			control = true
		case "offline_access":
			offline = true
		default:
			return "", false
		}
	}
	if !control {
		return "", false
	}
	if offline {
		return "rn:control offline_access", true
	}
	return "rn:control", true
}

// Dynamic registration accepts only known OpenAI callback paths, then pins the
// exact URI for that client. It does not fetch arbitrary client-controlled URLs.
func permittedRedirect(raw string) bool {
	u, e := url.Parse(raw)
	if e != nil || u.Scheme != "https" || u.Host != "chatgpt.com" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.RawPath != "" || u.ForceQuery {
		return false
	}
	return u.Path == "/connector_platform_oauth_redirect" || callbackPattern.MatchString(u.Path)
}
