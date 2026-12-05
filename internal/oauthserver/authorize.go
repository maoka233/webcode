package oauthserver

import (
	"encoding/base64"
	"encoding/json"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

type grant struct {
	ClientID  string `json:"client_id"`
	Redirect  string `json:"redirect_uri"`
	Resource  string `json:"resource"`
	Scope     string `json:"scope"`
	Challenge string `json:"challenge"`
	Family    string `json:"family"`
}
type pending struct {
	Grant       grant  `json:"grant"`
	State       string `json:"state"`
	BrowserHash string `json:"browser_hash"`
	CSRFHash    string `json:"csrf_hash"`
}

func (s *Server) redirect(w http.ResponseWriter, r *http.Request, p pending, key, value string) {
	u, _ := url.Parse(p.Grant.Redirect)
	q := u.Query()
	q.Set(key, value)
	q.Set("state", p.State)
	q.Set("iss", s.cfg.Issuer)
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusSeeOther)
}
func (s *Server) authorize(w http.ResponseWriter, r *http.Request) {
	if !s.allow(w, "authorize", 120) {
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || !unique(q) {
		oauthError(w, 400, "invalid_request")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.loadClient(q.Get("client_id"))
	if !ok {
		oauthError(w, 400, "invalid_client")
		return
	}
	uri := q.Get("redirect_uri")
	if !slices.Contains(c.Redirects, uri) {
		oauthError(w, 400, "invalid_redirect_uri")
		return
	}
	p := pending{Grant: grant{ClientID: c.ID, Redirect: uri, Resource: s.cfg.Resource}, State: q.Get("state")}
	bad := func(code string) { s.redirect(w, r, p, "error", code) }
	if p.State == "" || len(p.State) > 2048 || q.Get("request") != "" || q.Get("request_uri") != "" {
		bad("invalid_request")
		return
	}
	if q.Get("response_type") != "code" {
		bad("unsupported_response_type")
		return
	}
	if mode := q.Get("response_mode"); mode != "" && mode != "query" {
		bad("invalid_request")
		return
	}
	if resource := q.Get("resource"); resource != "" && resource != s.cfg.Resource {
		bad("invalid_target")
		return
	}
	scope, ok := canonicalScope(q.Get("scope"))
	if !ok {
		bad("invalid_scope")
		return
	}
	p.Grant.Scope = scope
	challenge := q.Get("code_challenge")
	raw, err := base64.RawURLEncoding.DecodeString(challenge)
	if q.Get("code_challenge_method") != "S256" || !tokenPattern.MatchString(challenge) || err != nil || len(raw) != 32 {
		bad("invalid_request")
		return
	}
	p.Grant.Challenge = challenge
	id, err := randomToken()
	if err != nil {
		bad("server_error")
		return
	}
	csrf, err := randomToken()
	if err != nil {
		bad("server_error")
		return
	}
	browser := ""
	if cookie, e := r.Cookie(cookieName); e == nil && tokenPattern.MatchString(cookie.Value) {
		browser = cookie.Value
	}
	if browser == "" {
		browser, err = randomToken()
		if err != nil {
			bad("server_error")
			return
		}
	}
	p.BrowserHash = digest(browser)
	p.CSRFHash = digest(csrf)
	if _, err = s.db.Exec("DELETE FROM pending WHERE expires<=?", s.now().Unix()); err != nil {
		bad("server_error")
		return
	}
	var count int
	if err = s.db.QueryRow("SELECT COUNT(*) FROM pending").Scan(&count); err != nil {
		bad("server_error")
		return
	}
	if count >= 1024 {
		bad("temporarily_unavailable")
		return
	}
	if _, err = s.db.Exec("INSERT INTO pending(id,data,expires) VALUES(?,?,?)", id, pack(p), s.now().Add(10*time.Minute).Unix()); err != nil {
		bad("server_error")
		return
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: browser, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: 600})
	renderConsent(w, 200, c, p, id, csrf, "")
}
func allowedConsentOrigin(got, issuer string) bool {
	switch strings.TrimSpace(got) {
	case "", "null", issuer:
		return true
	default:
		return false
	}
}
func (s *Server) consent(w http.ResponseWriter, r *http.Request) {
	if !s.allow(w, "consent", 30) {
		return
	}
	if !allowedConsentOrigin(r.Header.Get("Origin"), s.cfg.Issuer) {
		oauthError(w, 403, "invalid_request")
		return
	}
	v, err := form(r)
	if err != nil {
		oauthError(w, 400, "invalid_request")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var raw string
	var expires int64
	var attempts int
	if err = s.db.QueryRow("SELECT data,expires,attempts FROM pending WHERE id=?", v.Get("transaction")).Scan(&raw, &expires, &attempts); err != nil || expires <= s.now().Unix() || attempts >= 5 {
		oauthError(w, 400, "invalid_request")
		return
	}
	var p pending
	if json.Unmarshal([]byte(raw), &p) != nil {
		oauthError(w, 500, "server_error")
		return
	}
	cookie, err := r.Cookie(cookieName)
	if err != nil || !equal(digest(cookie.Value), p.BrowserHash) || !equal(digest(v.Get("csrf")), p.CSRFHash) {
		oauthError(w, 403, "invalid_request")
		return
	}
	c, ok := s.loadClient(p.Grant.ClientID)
	if !ok {
		oauthError(w, 400, "invalid_client")
		return
	}
	if v.Get("decision") == "deny" {
		if _, err = s.db.Exec("DELETE FROM pending WHERE id=?", v.Get("transaction")); err != nil {
			oauthError(w, 500, "server_error")
			return
		}
		s.redirect(w, r, p, "error", "access_denied")
		return
	}
	if v.Get("decision") != "approve" || v.Get("consent") != "yes" {
		oauthError(w, 400, "invalid_request")
		return
	}
	password := strings.TrimSpace(v.Get("password"))
	if !equal(digest(password), s.ownerHash) {
		if _, err = s.db.Exec("UPDATE pending SET attempts=attempts+1 WHERE id=?", v.Get("transaction")); err != nil {
			oauthError(w, 500, "server_error")
			return
		}
		renderConsent(w, 401, c, p, v.Get("transaction"), v.Get("csrf"), "登录口令不正确，请使用本机生成的管理员口令。 / Incorrect owner password.")
		return
	}
	code, err := randomToken()
	if err != nil {
		oauthError(w, 500, "server_error")
		return
	}
	p.Grant.Family, err = randomToken()
	if err != nil {
		oauthError(w, 500, "server_error")
		return
	}
	tx, err := s.db.Begin()
	if err != nil {
		oauthError(w, 500, "server_error")
		return
	}
	defer tx.Rollback()
	if _, err = tx.Exec("DELETE FROM codes WHERE expires<=?", s.now().Unix()); err != nil {
		oauthError(w, 500, "server_error")
		return
	}
	var count int
	if err = tx.QueryRow("SELECT COUNT(*) FROM codes").Scan(&count); err != nil {
		oauthError(w, 500, "server_error")
		return
	}
	if count >= 1024 {
		oauthError(w, 503, "temporarily_unavailable")
		return
	}
	if _, err = tx.Exec("INSERT INTO codes(hash,data,expires) VALUES(?,?,?)", digest(code), pack(p.Grant), s.now().Add(2*time.Minute).Unix()); err != nil {
		oauthError(w, 500, "server_error")
		return
	}
	if _, err = tx.Exec("DELETE FROM pending WHERE id=?", v.Get("transaction")); err != nil {
		oauthError(w, 500, "server_error")
		return
	}
	if err = tx.Commit(); err != nil {
		oauthError(w, 500, "server_error")
		return
	}
	s.redirect(w, r, p, "code", code)
}

var consentPage = template.Must(template.New("consent").Parse(`<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Webcode · 授权连接</title>
<style>body{font:16px/1.6 system-ui,sans-serif;background:#f4f6f8;color:#17232f;margin:0;padding:40px 20px}main{max-width:560px;margin:0 auto;background:white;border:1px solid #dce2e8;border-radius:18px;padding:30px}h1{font-size:26px;margin:0 0 16px}.label{font-size:13px;color:#567;margin-top:14px}code{word-break:break-all;font-size:13px}.notice{background:#f3f6f8;padding:14px;border-radius:10px}.error{color:#a12222}input[type=password]{width:100%;box-sizing:border-box;padding:12px;border:1px solid #b7c2cc;border-radius:8px;font:inherit}button{border:0;border-radius:9px;padding:12px 20px;font:inherit;cursor:pointer;margin:16px 8px 0 0}button[value=approve]{background:#146746;color:white}small{color:#567}</style></head>
<body><main><small>WEBCODE · OWNER AUTHORIZATION</small><h1>连接你的 Webcode</h1>
<p>此应用请求访问你的开发节点。请输入<strong>本机生成的 Webcode 管理员登录口令</strong>，并确认下面的权限。</p>
<div class="notice"><strong>{{.Name}}</strong><div class="label">客户端名称由申请方提供；请核对回调地址。</div><code>{{.Redirect}}</code><div class="label">Client ID</div><code>{{.ClientID}}</code></div>
<p>授权范围：读取和修改工作区文件、执行命令，以及已启用的桌面操作。{{if .Offline}}允许在 30 天内刷新连接令牌，无需每次重新登录。{{end}}</p>
{{if .Error}}<p class="error" role="alert">{{.Error}}</p>{{end}}
<form method="post" action="/oauth/authorize"><input type="hidden" name="transaction" value="{{.Transaction}}"><input type="hidden" name="csrf" value="{{.CSRF}}">
<label for="password">管理员登录口令 / Owner password</label><input id="password" name="password" type="password" autocomplete="off" required maxlength="256" autofocus>
<p><label><input name="consent" type="checkbox" value="yes" required> 我确认授权此应用访问我的 Webcode 节点。</label></p>
<button name="decision" value="approve" type="submit">授权并连接</button><button name="decision" value="deny" type="submit" formnovalidate>取消</button></form>
<small>这是 Webcode 的本机管理员口令，不是 OpenAI 密码、API Key 或 Cloudflare Tunnel token。</small></main></body></html>`))

func renderConsent(w http.ResponseWriter, status int, c client, p pending, transaction, csrf, message string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = consentPage.Execute(w, map[string]any{"Name": c.Name, "ClientID": c.ID, "Redirect": p.Grant.Redirect, "Offline": strings.Contains(p.Grant.Scope, "offline_access"), "Transaction": transaction, "CSRF": csrf, "Error": message})
}
