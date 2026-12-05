package config

import (
	"crypto/tls"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"webcode/internal/gateway"
	"webcode/internal/security"
)

func TestNodeHTTPSConfigFilesAndBind(t *testing.T) {
	dir := t.TempDir()
	token := filepath.Join(dir, "node.token")
	os.WriteFile(token, []byte(strings.Repeat("a", 64)), 0600)
	path := filepath.Join(dir, "config.json")
	os.WriteFile(path, []byte(`{"node_auth_file":"node.token","allowed_host":"node.example","gateway":{"nodes":[{"node_id":"mac","instance_id":"inst_00000000000000000000000000000001","endpoint":"https://node.example/mcp","https_auth":{"token_file":"node.token","ca_file":"ca.pem","cloudflare_access":{"client_id_file":"access.id","client_secret_file":"access.secret"}}}]}}`), 0600)
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	a := c.Gateway.Nodes[0].HTTPSAuth
	if c.NodeAuthFile != token || a.TokenFile != token || a.CAFile != filepath.Join(dir, "ca.pem") || a.Access.ClientIDFile != filepath.Join(dir, "access.id") || a.Access.ClientSecretFile != filepath.Join(dir, "access.secret") {
		t.Fatal("relative authentication paths not resolved")
	}
	if _, _, err = c.HTTPOptions(); err == nil {
		t.Fatal("gateway accepting node token mode")
	}
	c.Gateway = nil
	o, tc, err := c.HTTPOptions()
	if err != nil || o.NodeCredential == nil || tc != nil {
		t.Fatal("node auth not loaded", err)
	}
	if err = ValidateBind("127.0.0.1:7331", o, nil); err != nil {
		t.Fatal(err)
	}
	if err = ValidateBind("0.0.0.0:7331", o, nil); err == nil {
		t.Fatal("public plaintext credential listener allowed")
	}
	if err = ValidateBind("0.0.0.0:7331", o, &tls.Config{MinVersion: tls.VersionTLS12}); err != nil {
		t.Fatal("authenticated TLS listener refused", err)
	}
	for name, bad := range map[string]Settings{"no-host": {NodeAuthFile: token}, "missing-file": {AllowedHost: "node.example", NodeAuthFile: filepath.Join(dir, "missing")}, "gateway": {AllowedHost: "node.example", NodeAuthFile: token, Gateway: &gateway.Config{}}} {
		t.Run(name, func(t *testing.T) {
			if _, _, err := bad.HTTPOptions(); err == nil {
				t.Fatal("invalid auth configuration accepted")
			}
		})
	}
	oauth := &security.OAuthConfig{Resource: "https://node.example/mcp", Issuer: "https://issuer.example", JWKSURL: "https://issuer.example/jwks", Subject: "owner", Scopes: []string{"rn:control"}}
	c.OAuth = oauth
	o, _, err = c.HTTPOptions()
	if err != nil || o.OAuth == nil || o.NodeCredential == nil {
		t.Fatal("independent OAuth/node credentials cannot coexist", err)
	}
}
