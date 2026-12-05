package config

import (
	"crypto/tls"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"webcode/internal/security"
	"webcode/internal/transport"
)

func TestStrictBoundedConfigAndRelativeCertificatePaths(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "config.json")
	for name, body := range map[string]string{"unknown": `{"typo":true}`, "nested_unknown": `{"oauth":{"typo":1}}`, "two_objects": `{} {}`, "trailing": `{} bad`, "null": `null`, "array": `[]`, "oversized": strings.Repeat(" ", 1<<20) + `{}`} {
		t.Run(name, func(t *testing.T) {
			os.WriteFile(file, []byte(body), 0600)
			if _, err := Load(file); err == nil {
				t.Fatal("bad config accepted")
			}
		})
	}
	if _, err := Load("relative.json"); err == nil {
		t.Fatal("relative configuration path accepted")
	}
	if _, err := Load(""); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(file, []byte(`{"tls":{"cert_file":"cert.pem","key_file":"key.pem","client_ca_file":"ca.pem","client_uri":"spiffe://rn-next/gateway/main"},"gateway":{"nodes":[{"node_id":"alpha","instance_id":"inst_00000000000000000000000000000000","endpoint":"https://127.0.0.1:123/mcp","tls":{"ca_file":"ca.pem","cert_file":"client.pem","key_file":"client.key","server_name":"localhost","server_uri":"spiffe://rn-next/node/alpha"}}]}}`), 0600)
	c, err := Load(file)
	if err != nil {
		t.Fatal(err)
	}
	if c.TLS.CertFile != filepath.Join(root, "cert.pem") || c.Gateway.Nodes[0].TLS.KeyFile != filepath.Join(root, "client.key") {
		t.Fatal("certificate paths not resolved relative to config")
	}
}
func TestHTTPConfigurationRejectsAmbiguity(t *testing.T) {
	goodOAuth := security.OAuthConfig{Resource: "https://rn.example/mcp", Issuer: "https://issuer.example", JWKSURL: "https://issuer.example/jwks", Subject: "owner", Scopes: []string{"rn:control"}}
	for name, c := range map[string]Settings{
		"empty_tls": {TLS: &ServerTLS{}}, "missing_key": {TLS: &ServerTLS{CertFile: "missing"}}, "orphan_jwks_ca": {JWKSCAFile: "ca.pem"},
		"conflicting_host": {OAuth: &goodOAuth, AllowedHost: "different.example"}, "host_path": {AllowedHost: "example.test/path"}, "host_userinfo": {AllowedHost: "user@example.test"}, "host_query": {AllowedHost: "example.test?x"}, "host_space": {AllowedHost: "example .test"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, err := c.HTTPOptions(); err == nil {
				t.Fatal("invalid settings accepted")
			}
		})
	}
	o, _, err := (Settings{OAuth: &goodOAuth}).HTTPOptions()
	if err != nil || o.AllowedHost != "rn.example" || o.OAuth == nil {
		t.Fatal("canonical resource not wired", err)
	}
	if err := ValidateBind("0.0.0.0:7440", transport.HTTPOptions{}, &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert}); err == nil {
		t.Fatal("public wildcard host accepted")
	}
}
