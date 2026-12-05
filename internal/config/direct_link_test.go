package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"webcode/internal/security"
)

func TestDirectLinkExplicitAdditiveConfig(t *testing.T) {
	root := t.TempDir()
	key := filepath.Join(root, "direct.key")
	cfg := filepath.Join(root, "server.json")
	if err := os.WriteFile(key, []byte(strings.Repeat("c4", 32)+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	oauth := &security.OAuthConfig{Resource: "https://wb.test/mcp", Issuer: "https://issuer.test", JWKSURL: "https://issuer.test/jwks", Subject: "owner", Scopes: []string{"rn:control"}}
	data, err := json.Marshal(Settings{OAuth: oauth, DirectLinkFile: "direct.key"})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(cfg, data, 0600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(cfg)
	if err != nil || c.DirectLinkFile != key {
		t.Fatalf("relative path not resolved: %v", err)
	}
	o, _, err := c.HTTPOptions()
	if err != nil || o.DirectLink == nil || o.OAuth == nil || o.AllowedHost != "wb.test" {
		t.Fatalf("endpoint not additive: %v", err)
	}
	if _, _, err = (Settings{DirectLinkFile: key}).HTTPOptions(); err == nil {
		t.Fatal("configuration silently exposes /mcp")
	}
	if _, _, err = (Settings{OAuth: oauth, DirectLinkFile: filepath.Join(root, "missing")}).HTTPOptions(); err == nil {
		t.Fatal("missing credential accepted")
	}
	o, _, err = (Settings{OAuth: oauth}).HTTPOptions()
	if err != nil || o.DirectLink != nil {
		t.Fatal("feature enabled by default")
	}
}
