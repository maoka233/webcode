package deploy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestIssuerMintsOwnerScopedAccessToken(t *testing.T) {
	root := t.TempDir()
	keys, e := loadOrCreateIssuer(root, "https://app-as.example.test", "owner", "rn:control")
	if e != nil {
		t.Fatal(e)
	}
	again, e := loadOrCreateIssuer(root, "https://app-as.example.test", "owner", "rn:control")
	if e != nil || again.KeyID != keys.KeyID {
		t.Fatal("issuer identity not persistent", e)
	}
	token, e := keys.mint("https://app.example.test/mcp", time.Minute)
	if e != nil || token == "" {
		t.Fatal(e)
	}
	srv := httptest.NewServer(issuerHandler(keys))
	defer srv.Close()
	res, e := http.Get(srv.URL + "/jwks")
	if e != nil {
		t.Fatal(e)
	}
	defer res.Body.Close()
	var set struct {
		Keys []struct {
			Kid string `json:"kid"`
		}
	}
	if json.NewDecoder(res.Body).Decode(&set) != nil || len(set.Keys) != 1 || set.Keys[0].Kid != keys.KeyID {
		t.Fatal("jwks missing")
	}
}

func TestPublicIssuerNeverMintsAnonymousTokens(t *testing.T) {
	keys, err := loadOrCreateIssuer(t.TempDir(), "https://issuer.example.test", "owner", "rn:control")
	if err != nil {
		t.Fatal(err)
	}
	handler := issuerHandler(keys)
	for _, method := range []string{"POST", "GET", "PUT"} {
		request := httptest.NewRequest(method, "https://issuer.example.test/token", strings.NewReader("grant_type=client_credentials&resource=https://app.example.test/mcp"))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		result := httptest.NewRecorder()
		handler.ServeHTTP(result, request)
		if result.Code != http.StatusNotFound || strings.Contains(result.Body.String(), "access_token") {
			t.Fatalf("public token endpoint must stay closed: %s %d", method, result.Code)
		}
	}
	meta := httptest.NewRecorder()
	handler.ServeHTTP(meta, httptest.NewRequest("GET", "https://issuer.example.test/.well-known/oauth-authorization-server", nil))
	var result map[string]any
	if err = json.Unmarshal(meta.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"token_endpoint", "grant_types_supported", "token_endpoint_auth_methods_supported"} {
		if _, ok := result[key]; ok {
			t.Errorf("JWKS-only service falsely advertises %s", key)
		}
	}
	if token, err := keys.mint("https://app.example.test/mcp", time.Minute); err != nil || token == "" {
		t.Fatal("local owner command must still work", err)
	}
}
