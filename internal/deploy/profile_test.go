package deploy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func fixtureProfile(t *testing.T) Profile {
	t.Helper()
	root := t.TempDir()
	return Profile{Application: "webcode", Name: "test-mac", Directory: filepath.Join(root, "install"), PublicURL: "https://app.example.test", Listen: "127.0.0.1:17361", MetricsListen: "127.0.0.1:17362", IssuerListen: "127.0.0.1:17363", Scope: "user", Role: "serve", NodeID: "mac", WorkspaceRoot: root, Tunnel: TunnelProfile{Mode: "token", TokenFile: filepath.Join(root, "tunnel.token")}}
}

func TestDeploymentProfileRejectsAmbiguity(t *testing.T) {
	cases := map[string]func(*Profile){
		"other_app": func(p *Profile) { p.Application = "other" }, "bad_name": func(p *Profile) { p.Name = "../foo" }, "bad_scope": func(p *Profile) { p.Scope = "magic" },
		"relative_dir": func(p *Profile) { p.Directory = "relative" }, "root_dir": func(p *Profile) { p.Directory = filepath.VolumeName(p.Directory) + string(filepath.Separator) },
		"plain_public": func(p *Profile) { p.PublicURL = "http://app.example.test" }, "public_credentials": func(p *Profile) { p.PublicURL = "https://user:secret@app.example.test" },
		"public_path": func(p *Profile) { p.PublicURL += "/mcp" }, "public_query": func(p *Profile) { p.PublicURL += "?token=private" }, "public_fragment": func(p *Profile) { p.PublicURL += "#a" },
		"ip_origin": func(p *Profile) { p.PublicURL = "https://192.0.2.1" }, "random_domain": func(p *Profile) { p.PublicURL = "https://random.trycloudflare.com" },
		"wildcard": func(p *Profile) { p.PublicURL = "https://*.example.test" }, "public_listen": func(p *Profile) { p.Listen = "0.0.0.0:7361" },
		"random_port": func(p *Profile) { p.Listen = "127.0.0.1:0" }, "privileged_port": func(p *Profile) { p.Listen = "127.0.0.1:80" }, "service_port": func(p *Profile) { p.Listen = "127.0.0.1:http" },
		"same_ports": func(p *Profile) { p.MetricsListen = p.Listen }, "protocol": func(p *Profile) { p.Tunnel.Protocol = "ssh" },
		"token_missing": func(p *Profile) { p.Tunnel.TokenFile = "" }, "token_mixed": func(p *Profile) { p.Tunnel.APITokenFile = "something" },
		"api_incomplete": func(p *Profile) { p.Tunnel = TunnelProfile{Mode: "api", AccountID: strings.Repeat("a", 32)} },
		"role":           func(p *Profile) { p.Role = "stdio" }, "missing_root": func(p *Profile) { p.WorkspaceRoot = "" }, "missing_node": func(p *Profile) { p.NodeID = "" },
		"gateway_with_node": func(p *Profile) { p.Role = "gateway" },
		"reserved_cpa":      func(p *Profile) { p.PublicURL = "https://cpa.legacy.example.test" },
		"reserved_cpa_com":  func(p *Profile) { p.PublicURL = "https://cpa.example.test" },
		"same_issuer":       func(p *Profile) { p.IssuerURL = p.PublicURL },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			p := fixtureProfile(t)
			change(&p)
			if e := p.Validate(); e == nil {
				t.Fatal("unsafe or ambiguous profile accepted")
			}
		})
	}
	p := fixtureProfile(t)
	p.Listen = ""
	p.MetricsListen = ""
	p.IssuerListen = ""
	p.Scope = ""
	p.Role = ""
	if e := p.Validate(); e != nil {
		t.Fatal(e)
	}
	if p.Listen != "127.0.0.1:7361" || p.Scope != "user" || p.Role != "serve" || p.Tunnel.Protocol != "auto" || p.IssuerURL != "https://app-as.example.test" {
		t.Fatal("defaults not explicit", p)
	}
	p = fixtureProfile(t)
	p.Role = "gateway"
	p.WorkspaceRoot = ""
	p.NodeID = ""
	if e := p.Validate(); e != nil {
		t.Fatal(e)
	}
	p = fixtureProfile(t)
	p.Tunnel = TunnelProfile{Mode: "api", APITokenFile: "token", AccountID: strings.Repeat("a", 32), ZoneID: strings.Repeat("b", 32)}
	if e := p.Validate(); e != nil {
		t.Fatal(e)
	}
	p = fixtureProfile(t)
	p.Tunnel = TunnelProfile{Mode: "api", APIKeyFile: "key", APIEmail: "ops@example.test", AccountID: strings.Repeat("a", 32), ZoneID: strings.Repeat("b", 32)}
	if e := p.Validate(); e != nil {
		t.Fatal(e)
	}
}

func TestAgentDockAdapterProfile(t *testing.T) {
	p := fixtureProfile(t)
	p.Application = "agentdock"
	p.Binary = "/absolute/agentdock"
	p.EnvironmentFile = "/absolute/environment.json"
	p.ServerConfig = ""
	p.Role = ""
	p.NodeID = ""
	p.WorkspaceRoot = ""
	if e := p.Validate(); e != nil {
		t.Fatal(e)
	}
	for name, change := range map[string]func(*Profile){"binary": func(p *Profile) { p.Binary = "" }, "environment": func(p *Profile) { p.EnvironmentFile = "" }, "webcode_config": func(p *Profile) { p.ServerConfig = "webcode.json" }, "node_flag": func(p *Profile) { p.NodeID = "node" }} {
		t.Run(name, func(t *testing.T) {
			c := p
			change(&c)
			if c.Validate() == nil {
				t.Fatal("conflicting adapter inputs accepted")
			}
		})
	}
}

func TestStrictProfileAndRelativeFiles(t *testing.T) {
	p := fixtureProfile(t)
	root := filepath.Dir(p.Directory)
	file := filepath.Join(root, "deploy.json")
	p.Directory = "install"
	p.Tunnel.TokenFile = "private/token"
	b, _ := json.Marshal(p)
	if e := os.WriteFile(file, b, 0600); e != nil {
		t.Fatal(e)
	}
	got, e := Load(file)
	if e != nil {
		t.Fatal(e)
	}
	if got.Directory != filepath.Join(root, "install") || got.Tunnel.TokenFile != filepath.Join(root, "private/token") {
		t.Fatal("relative input paths not resolved")
	}
	for _, raw := range []string{"null", `{"unknown":1}`, string(b) + ` {}`, strings.Repeat("x", 129<<10)} {
		os.WriteFile(file, []byte(raw), 0600)
		if _, e = Load(file); e == nil {
			t.Fatal("invalid JSON accepted")
		}
	}
	if _, e = Load("relative.json"); e == nil {
		t.Fatal("relative profile accepted")
	}
}

func TestSecretNeverAcceptsUnsafeInput(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "token")
	for _, raw := range []string{"", "short", strings.Repeat("a", 20) + "\n" + strings.Repeat("b", 20), strings.Repeat("a", (32<<10)+1)} {
		os.WriteFile(path, []byte(raw), 0600)
		if _, e := secret(path); e == nil {
			t.Fatal("invalid token accepted")
		}
	}
	want := strings.Repeat("s", 40)
	os.WriteFile(path, []byte(want+"\n"), 0600)
	if got, e := secret(path); e != nil || got != want {
		t.Fatal("valid private token not read", e)
	}
	if runtime.GOOS != "windows" {
		os.Chmod(path, 0644)
		if _, e := secret(path); e == nil {
			t.Fatal("public permissions accepted")
		}
		os.Chmod(path, 0600)
		link := filepath.Join(root, "link")
		if e := os.Symlink(path, link); e != nil {
			t.Fatal(e)
		}
		if _, e := secret(link); e == nil {
			t.Fatal("symlink secret accepted")
		}
	}
}
