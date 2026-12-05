package oauthserver

import (
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
)

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	if !s.allow(w, "token", 600) {
		return
	}
	v, err := form(r)
	if err != nil {
		oauthError(w, 400, "invalid_request")
		return
	}
	mode := v.Get("grant_type")
	if mode != "authorization_code" && mode != "refresh_token" {
		oauthError(w, 400, "unsupported_grant_type")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.authenticate(r, v)
	if !ok {
		w.Header().Set("WWW-Authenticate", `Basic realm="webcode-oauth"`)
		oauthError(w, 401, "invalid_client")
		return
	}
	raw, table := v.Get("code"), "codes"
	if mode == "refresh_token" {
		raw = v.Get("refresh_token")
		table = "refresh_tokens"
	}
	if !tokenPattern.MatchString(raw) {
		oauthError(w, 400, "invalid_grant")
		return
	}
	tx, err := s.db.Begin()
	if err != nil {
		oauthError(w, 500, "server_error")
		return
	}
	defer tx.Rollback()
	var data string
	var expires int64
	var used int
	// table is a server-selected constant, never a request string.
	if err = tx.QueryRow("SELECT data,expires,used FROM "+table+" WHERE hash=?", digest(raw)).Scan(&data, &expires, &used); err != nil || expires <= s.now().Unix() {
		oauthError(w, 400, "invalid_grant")
		return
	}
	var g grant
	if json.Unmarshal([]byte(data), &g) != nil {
		oauthError(w, 500, "server_error")
		return
	}
	if g.ClientID != c.ID || g.Resource != s.cfg.Resource {
		oauthError(w, 400, "invalid_grant")
		return
	}
	if resource := v.Get("resource"); resource != "" && resource != g.Resource {
		oauthError(w, 400, "invalid_target")
		return
	}
	if scope := v.Get("scope"); scope != "" {
		canonical, ok := canonicalScope(scope)
		if !ok || canonical != g.Scope {
			oauthError(w, 400, "invalid_scope")
			return
		}
	}
	if mode == "authorization_code" {
		verifier := v.Get("code_verifier")
		hashed := sha256.Sum256([]byte(verifier))
		if v.Get("redirect_uri") != g.Redirect || !verifierPattern.MatchString(verifier) || !equal(base64.RawURLEncoding.EncodeToString(hashed[:]), g.Challenge) {
			oauthError(w, 400, "invalid_grant")
			return
		}
	} else {
		var revoked int
		var familyExpiry int64
		if tx.QueryRow("SELECT expires,revoked FROM families WHERE id=?", g.Family).Scan(&familyExpiry, &revoked) != nil || revoked != 0 || familyExpiry <= s.now().Unix() {
			oauthError(w, 400, "invalid_grant")
			return
		}
	}
	if used != 0 {
		// A replay by the bound client invalidates the refresh family. Access JWTs
		// remain bounded by AccessTTL; this service does not promise instant JWT revocation.
		if _, err = tx.Exec("UPDATE families SET revoked=1 WHERE id=?", g.Family); err != nil {
			oauthError(w, 500, "server_error")
			return
		}
		if err = tx.Commit(); err != nil {
			oauthError(w, 500, "server_error")
			return
		}
		oauthError(w, 400, "invalid_grant")
		return
	}
	wantsRefresh := strings.Contains(g.Scope, "offline_access")
	newRefresh := ""
	if wantsRefresh {
		if _, err = tx.Exec("DELETE FROM refresh_tokens WHERE expires<=?", s.now().Unix()); err != nil {
			oauthError(w, 500, "server_error")
			return
		}
		if _, err = tx.Exec("DELETE FROM families WHERE expires<=?", s.now().Unix()); err != nil {
			oauthError(w, 500, "server_error")
			return
		}
		var count int
		if err = tx.QueryRow("SELECT COUNT(*) FROM refresh_tokens").Scan(&count); err != nil {
			oauthError(w, 500, "server_error")
			return
		}
		if count >= 8192 {
			oauthError(w, 503, "temporarily_unavailable")
			return
		}
		newRefresh, err = randomToken()
		if err != nil {
			oauthError(w, 500, "server_error")
			return
		}
		if mode == "authorization_code" {
			expires = s.now().Add(RefreshTTL).Unix()
			if _, err = tx.Exec("INSERT INTO families(id,expires) VALUES(?,?)", g.Family, expires); err != nil {
				oauthError(w, 500, "server_error")
				return
			}
		}
		if _, err = tx.Exec("INSERT INTO refresh_tokens(hash,data,expires) VALUES(?,?,?)", digest(newRefresh), pack(g), expires); err != nil {
			oauthError(w, 500, "server_error")
			return
		}
	}
	access, err := s.cfg.Mint(g.Scope)
	if err != nil {
		oauthError(w, 500, "server_error")
		return
	}
	if _, err = tx.Exec("UPDATE "+table+" SET used=1 WHERE hash=?", digest(raw)); err != nil {
		oauthError(w, 500, "server_error")
		return
	}
	if err = tx.Commit(); err != nil {
		oauthError(w, 500, "server_error")
		return
	}
	out := map[string]any{"access_token": access, "token_type": "Bearer", "expires_in": int(AccessTTL.Seconds()), "scope": g.Scope}
	if newRefresh != "" {
		out["refresh_token"] = newRefresh
	}
	jsonReply(w, 200, out)
}
func (s *Server) revoke(w http.ResponseWriter, r *http.Request) {
	if !s.allow(w, "revoke", 120) {
		return
	}
	v, err := form(r)
	if err != nil {
		oauthError(w, 400, "invalid_request")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.authenticate(r, v)
	if !ok {
		oauthError(w, 401, "invalid_client")
		return
	}
	var data string
	if tokenPattern.MatchString(v.Get("token")) {
		err = s.db.QueryRow("SELECT data FROM refresh_tokens WHERE hash=?", digest(v.Get("token"))).Scan(&data)
		if err != nil && err != sql.ErrNoRows {
			oauthError(w, 500, "server_error")
			return
		}
		if err == nil {
			var g grant
			if json.Unmarshal([]byte(data), &g) != nil {
				oauthError(w, 500, "server_error")
				return
			}
			if g.ClientID == c.ID {
				if _, err = s.db.Exec("UPDATE families SET revoked=1 WHERE id=?", g.Family); err != nil {
					oauthError(w, 500, "server_error")
					return
				}
			}
		}
	}
	jsonReply(w, 200, map[string]any{})
}
