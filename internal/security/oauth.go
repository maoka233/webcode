// Package security keeps HTTP authentication separate from MCP and work state.
package security

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

// OAuthConfig describes a single-owner OAuth resource server, NOT an issuer.
// Authorization code, PKCE, consent and refresh belong to the configured AS.
// These are access tokens for Resource; an ID token for another audience is invalid.
type OAuthConfig struct {
	Resource        string   `json:"resource"`
	Issuer          string   `json:"issuer"`
	JWKSURL         string   `json:"jwks_url"`
	JWKSLoopbackURL string   `json:"jwks_loopback_url,omitempty"`
	Subject         string   `json:"subject"`
	Scopes          []string `json:"scopes"`
}

type ResourceServer struct {
	config            OAuthConfig
	client            *http.Client
	metadataURL       string
	fetchURL          string
	fetchHost         string
	mu                sync.Mutex
	keys              jose.JSONWebKeySet
	loaded, attempted time.Time
}

func HTTPSURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" || u.Opaque != "" {
		return nil, errors.New("expected an absolute HTTPS URL without userinfo, query or fragment")
	}
	return u, nil
}

func NewResourceServer(c OAuthConfig, client *http.Client) (*ResourceServer, error) {
	u, err := HTTPSURL(c.Resource)
	if err != nil || u.Path != "/mcp" || u.RawPath != "" {
		return nil, errors.New("OAuth resource must be a canonical HTTPS URL ending in /mcp")
	}
	if _, err = HTTPSURL(c.Issuer); err != nil {
		return nil, fmt.Errorf("issuer: %w", err)
	}
	jwksURL, err := HTTPSURL(c.JWKSURL)
	if err != nil {
		return nil, fmt.Errorf("jwks_url: %w", err)
	}
	fetchURL, fetchHost := c.JWKSURL, ""
	if c.JWKSLoopbackURL != "" {
		if jwksURL.RawPath != "" || jwksURL.ForceQuery || strings.ContainsAny(c.JWKSURL, "?#") {
			return nil, errors.New("jwks_loopback_url requires a canonical jwks_url path")
		}
		local, err := LoopbackHTTPURL(c.JWKSLoopbackURL, jwksURL.Path)
		if err != nil {
			return nil, fmt.Errorf("jwks_loopback_url: %w", err)
		}
		fetchURL, fetchHost = local.String(), jwksURL.Host
		// This explicit local override never uses environment proxies or an
		// injected transport. The canonical URL still defines HTTP Host and trust.
		client = &http.Client{Transport: &http.Transport{
			Proxy:                  nil,
			DialContext:            (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			ResponseHeaderTimeout:  5 * time.Second,
			IdleConnTimeout:        30 * time.Second,
			MaxIdleConnsPerHost:    2,
			MaxResponseHeaderBytes: 32768,
		}}
	}
	if c.Subject == "" || len(c.Subject) > 512 || len(c.Scopes) == 0 {
		return nil, errors.New("single-owner subject and at least one scope are required")
	}
	for _, s := range c.Scopes {
		if s == "" || strings.ContainsAny(s, " \t\n\r\"\\") {
			return nil, errors.New("invalid OAuth scope")
		}
	}
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	copyClient := *client
	copyClient.Timeout = 5 * time.Second
	copyClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return errors.New("JWKS redirects are disabled; configure its canonical URL")
	}
	return &ResourceServer{config: c, client: &copyClient, fetchURL: fetchURL, fetchHost: fetchHost, metadataURL: u.Scheme + "://" + u.Host + "/.well-known/oauth-protected-resource/mcp"}, nil
}

func (s *ResourceServer) Metadata() http.Handler {
	return auth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
		Resource: s.config.Resource, AuthorizationServers: []string{s.config.Issuer}, ScopesSupported: s.config.Scopes,
	})
}
func (s *ResourceServer) Protect(next http.Handler) http.Handler {
	h := auth.RequireBearerToken(s.Verify, &auth.RequireBearerTokenOptions{ResourceMetadataURL: s.metadataURL, Scopes: s.config.Scopes})(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		// OAuth credentials are accepted only in Authorization, never in URLs/cookies.
		if _, exists := r.URL.Query()["access_token"]; exists {
			http.Error(w, "access_token query parameter is not supported", http.StatusBadRequest)
			return
		}
		if len(r.Header.Values("Authorization")) > 1 {
			http.Error(w, "multiple Authorization headers", http.StatusBadRequest)
			return
		}
		h.ServeHTTP(&challengeWriter{ResponseWriter: w}, r)
	})
}

type challengeWriter struct{ http.ResponseWriter }

func (w *challengeWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *challengeWriter) WriteHeader(code int) {
	if code == http.StatusUnauthorized || code == http.StatusForbidden {
		value := w.Header().Get("WWW-Authenticate")
		if value != "" {
			name := "invalid_token"
			if code == http.StatusForbidden {
				name = "insufficient_scope"
			}
			w.Header().Set("WWW-Authenticate", value+", error=\""+name+"\"")
		}
	}
	w.ResponseWriter.WriteHeader(code)
}

var accessAlgorithms = []jose.SignatureAlgorithm{jose.RS256, jose.PS256, jose.ES256, jose.EdDSA}

func (s *ResourceServer) Verify(ctx context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
	invalid := func() (*auth.TokenInfo, error) { return nil, auth.ErrInvalidToken }
	if len(token) == 0 || len(token) > 16384 {
		return invalid()
	}
	signed, err := jwt.ParseSigned(token, accessAlgorithms)
	if err != nil || len(signed.Headers) != 1 || signed.Headers[0].KeyID == "" {
		return invalid()
	}
	header := signed.Headers[0]
	keys, err := s.getKeys(ctx, header.KeyID)
	if err != nil {
		return invalid()
	} // Do not expose token/key/network details to callers.
	for _, key := range keys {
		if key.Use != "" && key.Use != "sig" {
			continue
		}
		if key.Algorithm != "" && key.Algorithm != header.Algorithm {
			continue
		}
		if !key.IsPublic() {
			continue
		}
		var claims jwt.Claims
		var custom struct {
			Scope string   `json:"scope"`
			SCP   []string `json:"scp"`
		}
		if signed.Claims(key.Key, &claims, &custom) != nil {
			continue
		}
		if claims.Expiry == nil || claims.Subject == "" {
			return invalid()
		}
		if claims.ValidateWithLeeway(jwt.Expected{Issuer: s.config.Issuer, Subject: s.config.Subject, AnyAudience: jwt.Audience{s.config.Resource}, Time: time.Now()}, 0) != nil {
			return invalid()
		}
		scopes := strings.Fields(custom.Scope)
		if len(scopes) == 0 {
			scopes = custom.SCP
		}
		return &auth.TokenInfo{UserID: claims.Subject, Expiration: claims.Expiry.Time(), Scopes: scopes, Extra: map[string]any{"issuer": claims.Issuer}}, nil
	}
	return invalid()
}

// Bounded five-minute JWKS cache with throttled unknown-kid refresh. Never use
// token-controlled jku/x5u URLs, never accept symmetric/private JWKs, never keep
// stale keys indefinitely during an issuer outage.
func (s *ResourceServer) getKeys(ctx context.Context, kid string) ([]jose.JSONWebKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	matches := s.keys.Key(kid)
	if len(matches) > 0 && now.Sub(s.loaded) < 5*time.Minute {
		return matches, nil
	}
	if !s.attempted.IsZero() && now.Sub(s.attempted) < time.Second {
		return nil, errors.New("JWKS refresh throttled")
	}
	s.attempted = now
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.fetchURL, nil)
	if err != nil {
		return nil, err
	}
	if s.fetchHost != "" {
		req.Host = s.fetchHost
	}
	res, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, errors.New("JWKS endpoint unavailable")
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, (1<<20)+1))
	if err != nil || len(data) > 1<<20 {
		return nil, errors.New("JWKS response exceeds limit")
	}
	var set jose.JSONWebKeySet
	if json.Unmarshal(data, &set) != nil || len(set.Keys) == 0 || len(set.Keys) > 32 {
		return nil, errors.New("invalid JWKS")
	}
	for _, key := range set.Keys {
		if !key.Valid() || !key.IsPublic() || key.KeyID == "" {
			return nil, errors.New("invalid public signing key")
		}
	}
	s.keys, s.loaded = set, now
	return set.Key(kid), nil
}
