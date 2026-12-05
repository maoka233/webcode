package oauthserver

import (
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"
)

type client struct {
	ID         string   `json:"client_id"`
	Name       string   `json:"client_name"`
	Redirects  []string `json:"redirect_uris"`
	Method     string   `json:"token_endpoint_auth_method"`
	SecretHash string   `json:"secret_hash,omitempty"`
}

func (s *Server) register(w http.ResponseWriter, r *http.Request) {
	if !s.allow(w, "register", 30) {
		return
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		oauthError(w, 400, "invalid_client_metadata")
		return
	}
	var in struct {
		Name      string   `json:"client_name"`
		Redirects []string `json:"redirect_uris"`
		Method    string   `json:"token_endpoint_auth_method"`
		Grants    []string `json:"grant_types"`
		Responses []string `json:"response_types"`
		Scope     string   `json:"scope"`
	}
	d := json.NewDecoder(r.Body)
	if d.Decode(&in) != nil {
		oauthError(w, 400, "invalid_client_metadata")
		return
	}
	var extra any
	if d.Decode(&extra) != io.EOF {
		oauthError(w, 400, "invalid_client_metadata")
		return
	}
	if len(in.Redirects) == 0 || len(in.Redirects) > 8 {
		oauthError(w, 400, "invalid_redirect_uri")
		return
	}
	for _, uri := range in.Redirects {
		if !permittedRedirect(uri) {
			oauthError(w, 400, "invalid_redirect_uri")
			return
		}
	}
	if in.Name == "" {
		in.Name = "MCP client"
	}
	if len(in.Name) > 128 || !utf8.ValidString(in.Name) || strings.ContainsAny(in.Name, "\r\n\x00") {
		oauthError(w, 400, "invalid_client_metadata")
		return
	}
	if in.Method == "" {
		in.Method = "client_secret_basic"
	}
	if !slices.Contains([]string{"none", "client_secret_basic", "client_secret_post"}, in.Method) {
		oauthError(w, 400, "invalid_client_metadata")
		return
	}
	for _, v := range in.Grants {
		if v != "authorization_code" && v != "refresh_token" {
			oauthError(w, 400, "invalid_client_metadata")
			return
		}
	}
	if len(in.Grants) > 0 && !slices.Contains(in.Grants, "authorization_code") {
		oauthError(w, 400, "invalid_client_metadata")
		return
	}
	for _, v := range in.Responses {
		if v != "code" {
			oauthError(w, 400, "invalid_client_metadata")
			return
		}
	}
	scope, ok := canonicalScope(in.Scope)
	if !ok {
		oauthError(w, 400, "invalid_scope")
		return
	}
	id, err := randomToken()
	if err != nil {
		oauthError(w, 500, "server_error")
		return
	}
	c := client{ID: "wc_" + id, Name: in.Name, Redirects: in.Redirects, Method: in.Method}
	secret := ""
	if c.Method != "none" {
		secret, err = randomToken()
		if err != nil {
			oauthError(w, 500, "server_error")
			return
		}
		c.SecretHash = digest(secret)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var count int
	if err = s.db.QueryRow("SELECT COUNT(*) FROM clients").Scan(&count); err != nil {
		oauthError(w, 500, "server_error")
		return
	}
	if count >= 1024 {
		oauthError(w, 503, "temporarily_unavailable")
		return
	}
	if _, err = s.db.Exec("INSERT INTO clients(id,data) VALUES(?,?)", c.ID, pack(c)); err != nil {
		oauthError(w, 500, "server_error")
		return
	}
	out := map[string]any{"client_id": c.ID, "client_name": c.Name, "redirect_uris": c.Redirects, "token_endpoint_auth_method": c.Method, "client_id_issued_at": s.now().Unix(), "grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"}, "scope": scope}
	if secret != "" {
		out["client_secret"] = secret
		out["client_secret_expires_at"] = 0
	}
	jsonReply(w, 201, out)
}
func (s *Server) loadClient(id string) (client, bool) {
	var c client
	if len(id) > 128 || !strings.HasPrefix(id, "wc_") {
		return c, false
	}
	var data string
	if s.db.QueryRow("SELECT data FROM clients WHERE id=?", id).Scan(&data) != nil {
		return c, false
	}
	if json.Unmarshal([]byte(data), &c) != nil || c.ID != id {
		return client{}, false
	}
	return c, true
}

// Each client uses exactly its registered authentication method. PKCE is still
// mandatory even for clients which hold a secret.
func (s *Server) authenticate(r *http.Request, v url.Values) (client, bool) {
	var empty client
	if len(r.Header.Values("Authorization")) > 1 || v.Get("client_assertion") != "" {
		return empty, false
	}
	id, secret, method := v.Get("client_id"), v.Get("client_secret"), "none"
	if r.Header.Get("Authorization") != "" {
		u, p, ok := r.BasicAuth()
		if !ok || secret != "" {
			return empty, false
		}
		var err error
		u, err = url.QueryUnescape(u)
		if err != nil {
			return empty, false
		}
		p, err = url.QueryUnescape(p)
		if err != nil {
			return empty, false
		}
		if id != "" && id != u {
			return empty, false
		}
		id = u
		secret = p
		method = "client_secret_basic"
	} else if secret != "" {
		method = "client_secret_post"
	}
	c, ok := s.loadClient(id)
	if !ok || c.Method != method {
		return empty, false
	}
	if method != "none" && !equal(digest(secret), c.SecretHash) {
		return empty, false
	}
	return c, true
}
