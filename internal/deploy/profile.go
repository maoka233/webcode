// Package deploy installs independently owned application and named-tunnel services.
// It is an operator CLI, not an MCP tool and not an authorization server.
package deploy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

type Profile struct {
	Application           string        `json:"application"`
	Name                  string        `json:"name"`
	Directory             string        `json:"directory"`
	Scope                 string        `json:"scope"`
	PublicURL             string        `json:"public_url"`
	IssuerURL             string        `json:"issuer_url,omitempty"`
	Listen                string        `json:"listen"`
	MetricsListen         string        `json:"metrics_listen"`
	IssuerListen          string        `json:"issuer_listen,omitempty"`
	Binary                string        `json:"binary,omitempty"`
	Cloudflared           string        `json:"cloudflared,omitempty"`
	ServerConfig          string        `json:"server_config,omitempty"`
	EnvironmentFile       string        `json:"environment_file,omitempty"`
	NodeID                string        `json:"node_id,omitempty"`
	WorkspaceRoot         string        `json:"workspace_root,omitempty"`
	Role                  string        `json:"role,omitempty"`
	OriginCAFile          string        `json:"origin_ca_file,omitempty"`
	VerificationTokenFile string        `json:"verification_token_file,omitempty"`
	Tunnel                TunnelProfile `json:"tunnel"`
}

type TunnelProfile struct {
	Mode         string `json:"mode"`
	TokenFile    string `json:"token_file,omitempty"`
	APITokenFile string `json:"api_token_file,omitempty"`
	APIKeyFile   string `json:"api_key_file,omitempty"`
	APIEmail     string `json:"api_email,omitempty"`
	AccountID    string `json:"account_id,omitempty"`
	ZoneID       string `json:"zone_id,omitempty"`
	Protocol     string `json:"protocol,omitempty"`
}

var nameRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,39}$`)
var hexID = regexp.MustCompile(`^[a-f0-9]{32}$`)
var uuidRE = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)

var reservedHosts = map[string]string{
	"rn.example.test":              "RN MCP named tunnel",
	"agentdock.example.test":       "AgentDock named tunnel",
	"cpa.example.test":             "CPA named tunnel",
	"cpa-ui.example.test":          "CPA UI named tunnel",
	"google.example.test":          "CPA google named tunnel",
	"gmanage.example.test":         "CPA gmanage named tunnel",
	"api.example.test":             "Sub2API named tunnel",
	"pi.example.test":              "Pi Anywhere named tunnel",
	"rn.legacy.example.test":        "RN MCP named tunnel",
	"agentdock.legacy.example.test": "AgentDock named tunnel",
	"cpa.legacy.example.test":       "CPA named tunnel",
	"cpa-ui.legacy.example.test":    "CPA UI named tunnel",
	"google.legacy.example.test":    "CPA google named tunnel",
	"gmanage.legacy.example.test":   "CPA gmanage named tunnel",
	"api.legacy.example.test":       "Sub2API named tunnel",
}

func Load(path string) (Profile, error) {
	var p Profile
	if !filepath.IsAbs(path) {
		return p, errors.New("deployment profile path must be absolute")
	}
	if err := readJSON(path, &p, 128<<10); err != nil {
		return p, err
	}
	base := filepath.Dir(path)
	for _, s := range []*string{&p.Directory, &p.Binary, &p.Cloudflared, &p.ServerConfig, &p.EnvironmentFile, &p.WorkspaceRoot, &p.OriginCAFile, &p.VerificationTokenFile, &p.Tunnel.TokenFile, &p.Tunnel.APITokenFile, &p.Tunnel.APIKeyFile} {
		if *s != "" && !filepath.IsAbs(*s) {
			*s = filepath.Join(base, *s)
		}
	}
	return p, p.Validate()
}

func (p *Profile) Validate() error {
	if p.Application != "webcode" && p.Application != "agentdock" {
		return errors.New("application must be webcode or agentdock")
	}
	if !nameRE.MatchString(p.Name) {
		return errors.New("name must be 1-40 lowercase letters, digits or hyphens")
	}
	if p.Scope == "" {
		p.Scope = "user"
	}
	if p.Scope != "user" && p.Scope != "system" {
		return errors.New("scope must be user or system")
	}
	if !filepath.IsAbs(p.Directory) || filepath.Dir(p.Directory) == p.Directory || strings.ContainsAny(p.Directory, "\n\r\x00") {
		return errors.New("directory must be a private absolute installation path, not a filesystem root")
	}
	if err := canonicalHTTPSOrigin(&p.PublicURL, "public_url"); err != nil {
		return err
	}
	if reason, ok := reservedHosts[p.host()]; ok {
		return fmt.Errorf("public_url is reserved for %s; choose an unused hostname", reason)
	}
	if p.IssuerURL == "" {
		p.IssuerURL = defaultIssuerURL(p.host())
	}
	if err := canonicalHTTPSOrigin(&p.IssuerURL, "issuer_url"); err != nil {
		return err
	}
	if p.issuerHost() == p.host() {
		return errors.New("issuer_url must be a different hostname than public_url")
	}
	if reason, ok := reservedHosts[p.issuerHost()]; ok {
		return fmt.Errorf("issuer_url is reserved for %s; choose an unused hostname", reason)
	}
	if p.Listen == "" {
		p.Listen = "127.0.0.1:7361"
	}
	if p.MetricsListen == "" {
		p.MetricsListen = "127.0.0.1:7362"
	}
	if p.IssuerListen == "" {
		p.IssuerListen = "127.0.0.1:7363"
	}
	seen := map[string]bool{}
	for _, addr := range []string{p.Listen, p.MetricsListen, p.IssuerListen} {
		if err := loopbackPort(addr); err != nil {
			return err
		}
		if seen[addr] {
			return errors.New("application, issuer and tunnel metrics ports must differ")
		}
		seen[addr] = true
	}
	if p.Tunnel.Protocol == "" {
		p.Tunnel.Protocol = "auto"
	}
	if p.Tunnel.Protocol != "auto" && p.Tunnel.Protocol != "http2" && p.Tunnel.Protocol != "quic" {
		return errors.New("tunnel protocol must be auto, http2 or quic")
	}
	switch p.Tunnel.Mode {
	case "token":
		if p.Tunnel.TokenFile == "" || p.Tunnel.APITokenFile != "" || p.Tunnel.APIKeyFile != "" || p.Tunnel.APIEmail != "" || p.Tunnel.AccountID != "" || p.Tunnel.ZoneID != "" {
			return errors.New("token mode requires only a private named-tunnel token file, not API management credentials")
		}
	case "api":
		if !hexID.MatchString(p.Tunnel.AccountID) || !hexID.MatchString(p.Tunnel.ZoneID) || p.Tunnel.TokenFile != "" {
			return errors.New("api mode requires explicit account_id, zone_id and one management credential")
		}
		token := p.Tunnel.APITokenFile != ""
		key := p.Tunnel.APIKeyFile != "" && validAPIEmail(p.Tunnel.APIEmail)
		if token == key || (p.Tunnel.APIKeyFile != "") != (p.Tunnel.APIEmail != "") {
			return errors.New("api mode requires either api_token_file or api_key_file+api_email, not both")
		}
	default:
		return errors.New("tunnel mode must be token or api")
	}
	if p.Application == "webcode" {
		if p.ServerConfig != "" {
			return errors.New("installer writes server_config; do not supply a conflicting file")
		}
		if p.EnvironmentFile != "" {
			return errors.New("webcode requires generated OAuth server config, not an environment file")
		}
		if p.Role == "" {
			p.Role = "serve"
		}
		if p.Role != "serve" && p.Role != "gateway" {
			return errors.New("webcode role must be serve or gateway")
		}
		if p.Role == "serve" && (p.WorkspaceRoot == "" || !nameRE.MatchString(p.NodeID)) {
			return errors.New("node installation requires an explicit workspace_root and stable node_id")
		}
		if p.Role == "gateway" && (p.WorkspaceRoot != "" || p.NodeID != "") {
			return errors.New("gateway uses its node registry, not node state/root flags")
		}
	} else {
		if p.Binary == "" || p.EnvironmentFile == "" || p.ServerConfig != "" {
			return errors.New("AgentDock adapter requires its existing binary and private JSON environment file")
		}
		if p.Role != "" || p.NodeID != "" || p.WorkspaceRoot != "" || p.OriginCAFile != "" {
			return errors.New("AgentDock runtime is configured by its own environment")
		}
	}
	return nil
}

func canonicalHTTPSOrigin(raw *string, field string) error {
	u, e := url.Parse(*raw)
	if e != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.Port() != "" || u.RawPath != "" || u.Opaque != "" {
		return fmt.Errorf("%s must be a canonical HTTPS origin without path, port or credentials", field)
	}
	if net.ParseIP(u.Hostname()) != nil || u.Hostname() == "localhost" || strings.ContainsAny(u.Hostname(), "* \t\r\n") {
		return fmt.Errorf("%s requires an owned fixed DNS hostname", field)
	}
	if strings.HasSuffix(u.Hostname(), ".trycloudflare.com") {
		return errors.New("quick/random tunnels are not stable production deployments")
	}
	*raw = "https://" + u.Hostname()
	return nil
}

func loopbackPort(addr string) error {
	host, port, e := net.SplitHostPort(addr)
	if e != nil || host != "127.0.0.1" || port == "" || port == "0" {
		return errors.New("listen addresses must be explicit 127.0.0.1:nonzero-port")
	}
	n, e := net.LookupPort("tcp", port)
	if e != nil || n < 1024 || n > 65535 {
		return errors.New("use an unprivileged explicit numeric port (1024-65535)")
	}
	for _, c := range port {
		if c < '0' || c > '9' {
			return errors.New("numeric port required")
		}
	}
	return nil
}

func validAPIEmail(s string) bool {
	return strings.Count(s, "@") == 1 && !strings.ContainsAny(s, " \t\r\n") && len(s) >= 6 && len(s) <= 254
}

func defaultIssuerURL(host string) string {
	name, rest, ok := strings.Cut(host, ".")
	if !ok {
		return "https://" + host + "-as"
	}
	return "https://" + name + "-as." + rest
}

func (p Profile) host() string { u, _ := url.Parse(p.PublicURL); return u.Hostname() }
func (p Profile) issuerHost() string {
	u, _ := url.Parse(p.IssuerURL)
	return u.Hostname()
}

func readJSON(path string, v any, max int64) error {
	f, e := os.Open(path)
	if e != nil {
		return e
	}
	defer f.Close()
	b, e := io.ReadAll(io.LimitReader(f, max+1))
	if e != nil {
		return e
	}
	if int64(len(b)) > max {
		return errors.New("JSON configuration exceeds size limit")
	}
	if bytes.Equal(bytes.TrimSpace(b), []byte("null")) {
		return errors.New("JSON object required")
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if e = d.Decode(v); e != nil {
		return e
	}
	var extra any
	if d.Decode(&extra) != io.EOF {
		return errors.New("exactly one JSON value required")
	}
	return nil
}

func privateRead(path string, max int64) ([]byte, error) {
	st, e := os.Lstat(path)
	if e != nil {
		return nil, e
	}
	if !st.Mode().IsRegular() {
		return nil, errors.New("secret must be a regular file, not a symlink")
	}
	if runtime.GOOS != "windows" && st.Mode().Perm()&0077 != 0 {
		return nil, fmt.Errorf("private file %s must have mode 0600", filepath.Base(path))
	}
	f, e := os.Open(path)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	b, e := io.ReadAll(io.LimitReader(f, max+1))
	if e != nil {
		return nil, e
	}
	if int64(len(b)) > max {
		return nil, errors.New("private file exceeds size limit")
	}
	return b, nil
}

func secret(path string) (string, error) {
	b, e := privateRead(path, 32<<10)
	if e != nil {
		return "", e
	}
	s := strings.TrimSpace(string(b))
	if len(s) < 16 || strings.ContainsAny(s, "\r\n\t ") {
		return "", errors.New("credential file must contain one nonempty token without whitespace")
	}
	return s, nil
}
