package gateway_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"webcode/internal/config"
	"webcode/internal/gateway"
	"webcode/internal/security"
)

func TestHTTPSNodeLinkPreparationIsPrivateAndDoesNotOverwrite(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "link")
	instance := "inst_" + strings.Repeat("a", 32)
	b, err := gateway.PrepareHTTPSLink("mac", instance, "https://mac.example/mcp", dir)
	if err != nil {
		t.Fatal(err)
	}
	secret, err := os.ReadFile(b.TokenFile)
	if err != nil {
		t.Fatal(err)
	}
	output, _ := json.Marshal(b)
	if strings.Contains(string(output), strings.TrimSpace(string(secret))) {
		t.Fatal("bundle output reveals credential")
	}
	if _, err := security.LoadNodeCredential(b.TokenFile); err != nil {
		t.Fatal(err)
	}
	nodeConfig, err := config.Load(b.NodeConfig)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = nodeConfig.HTTPOptions(); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(b.GatewayConfig)
	if err != nil {
		t.Fatal(err)
	}
	g, err := gateway.New(*cfg.Gateway)
	if err != nil {
		t.Fatal(err)
	}
	g.Close()
	if _, err = gateway.PrepareHTTPSLink("mac", instance, "https://mac.example/mcp", dir); err == nil {
		t.Fatal("overwrote existing bundle")
	}
	after, _ := os.ReadFile(b.TokenFile)
	if string(after) != string(secret) {
		t.Fatal("rotated on retry")
	}
	for name, endpoint := range map[string]string{"plaintext": "http://mac.example/mcp", "query": "https://mac.example/mcp?", "path": "https://mac.example/wrong", "userinfo": "https://user:password@mac.example/mcp"} {
		t.Run(name, func(t *testing.T) {
			bad := filepath.Join(t.TempDir(), "link")
			if _, err := gateway.PrepareHTTPSLink("mac", instance, endpoint, bad); err == nil {
				t.Fatal("invalid endpoint")
			}
			if _, err := os.Stat(bad); !os.IsNotExist(err) {
				t.Fatal("invalid attempt wrote credentials")
			}
		})
	}
}
