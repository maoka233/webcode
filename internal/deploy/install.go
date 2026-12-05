package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"webcode/internal/transport"
)

func Install(ctx context.Context, profilePath string) (*State, error) {
	p, e := Load(profilePath)
	if e != nil {
		return nil, rootError("profile", e)
	}
	s, unlock, e := openState(p)
	if e != nil {
		return nil, rootError("state", e)
	}
	defer unlock()
	if e = apply(ctx, s); e != nil {
		s.LastError = e.Error()
		_ = s.save()
		return s, e
	}
	s.LastError = ""
	s.Phase = "running"
	if e = s.save(); e != nil {
		return s, e
	}
	return s, nil
}

func apply(ctx context.Context, s *State) error {
	p := s.Profile
	if p.Application != "webcode" {
		return errors.New("this round only installs webcode; AgentDock is unchanged")
	}
	self, e := os.Executable()
	if e != nil {
		return e
	}
	appBin, e := readBinary(self)
	if e != nil {
		return rootError("application_binary", e)
	}
	cfBin, e := cloudBinary(ctx, p)
	if e != nil {
		return rootError("cloudflared", e)
	}
	rev := hash(append(append([]byte{}, appBin...), cfBin...))
	rel := filepath.Join(p.Directory, "releases", rev)
	if e = os.MkdirAll(rel, 0700); e != nil {
		return e
	}
	appPath := filepath.Join(rel, "webcode")
	cfPath := filepath.Join(rel, "cloudflared")
	if e = writeExecutable(appPath, appBin); e != nil {
		return e
	}
	if e = writeExecutable(cfPath, cfBin); e != nil {
		return e
	}
	if _, e = loadOrCreateIssuer(p.Directory, p.IssuerURL, "owner", "rn:control"); e != nil {
		return rootError("issuer", e)
	}
	serverCfg := map[string]any{
		"allowed_host": p.host(),
		"oauth": map[string]any{
			"resource": p.PublicURL + "/mcp",
			"issuer":   p.IssuerURL,
			"jwks_url": p.IssuerURL + "/jwks",
			"subject":  "owner",
			"scopes":   []string{"rn:control"},
		},
	}
	cfgPath := filepath.Join(p.Directory, "server.json")
	if e = writeJSON(cfgPath, serverCfg); e != nil {
		return e
	}
	r := Runtime{
		Application:   p.Application,
		Name:          p.Name,
		Binary:        appPath,
		Args:          []string{"serve", "--config", cfgPath, "--state", filepath.Join(p.Directory, "state"), "--node", p.NodeID, "--root", p.WorkspaceRoot, "--listen", p.Listen},
		Cloudflared:   cfPath,
		Origin:        "http://" + p.Listen,
		IssuerOrigin:  "http://" + p.IssuerListen,
		PublicURL:     p.PublicURL,
		IssuerURL:     p.IssuerURL,
		ExpectedTools: append([]string{}, transport.ToolNames...),
	}
	token, e := provision(ctx, s, r)
	if e != nil {
		return rootError("cloudflare", e)
	}
	if e = saveTunnelToken(s, token); e != nil {
		return e
	}
	tokenFile := filepath.Join(p.Directory, "tunnel.token")
	r.TunnelArgs = []string{
		"tunnel", "--no-autoupdate", "--protocol", p.Tunnel.Protocol,
		"--metrics", p.MetricsListen,
		"run", "--token-file", tokenFile,
	}
	if e = writeJSON(runtimeFile(p.Directory, rev), r); e != nil {
		return e
	}
	s.Pending = rev
	s.Phase = "hosting"
	if e = s.save(); e != nil {
		return e
	}
	units, e := hostUnits(s, r)
	if e != nil {
		return rootError("host", e)
	}
	for _, u := range units {
		if e = writeUnit(u); e != nil {
			return rootError("unit", e)
		}
		if e = loadUnit(u.Label); e != nil {
			return rootError("launch", e)
		}
	}
	if s.Current != "" && s.Current != rev {
		s.Previous = s.Current
	}
	s.Current = rev
	s.Pending = ""
	if e = pointer(p.Directory, rev); e != nil {
		return e
	}
	return verify(ctx, s)
}

func verify(ctx context.Context, s *State) error {
	deadline := time.Now().Add(90 * time.Second)
	var last error
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		last = checkOnce(s)
		if last == nil {
			if e := ProbeExternal(ctx, s.Profile.Directory); e == nil {
				return nil
			} else {
				last = e
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	return rootError("verify", last)
}

func checkOnce(s *State) error {
	if e := getJSON("http://"+s.Profile.Listen+"/healthz", s.Profile.host(), map[string]any{"status": "ok"}); e != nil {
		return fmt.Errorf("application health: %w", e)
	}
	if e := getJSON("http://"+s.Profile.IssuerListen+"/healthz", "", map[string]any{"status": "ok"}); e != nil {
		return fmt.Errorf("issuer health: %w", e)
	}
	if e := tcpReady(s.Profile.MetricsListen); e != nil {
		return fmt.Errorf("tunnel metrics: %w", e)
	}
	anon, e := http.NewRequest("POST", "http://"+s.Profile.Listen+"/mcp", strings.NewReader(`{}`))
	if e != nil {
		return e
	}
	anon.Header.Set("Content-Type", "application/json")
	anon.Host = s.Profile.host()
	ares, e := http.DefaultClient.Do(anon)
	if e != nil {
		return e
	}
	ares.Body.Close()
	if ares.StatusCode != 401 {
		return fmt.Errorf("anonymous MCP must return 401, got %d", ares.StatusCode)
	}
	return nil
}

func getJSON(raw, host string, want map[string]any) error {
	req, e := http.NewRequest(http.MethodGet, raw, nil)
	if e != nil {
		return e
	}
	if host != "" {
		req.Host = host
	}
	res, e := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if e != nil {
		return e
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return fmt.Errorf("HTTP %d", res.StatusCode)
	}
	var got map[string]any
	if json.NewDecoder(res.Body).Decode(&got) != nil {
		return errors.New("invalid JSON")
	}
	for k, v := range want {
		if fmt.Sprint(got[k]) != fmt.Sprint(v) {
			return fmt.Errorf("%s mismatch", k)
		}
	}
	return nil
}

func tcpReady(addr string) error {
	c, e := net.DialTimeout("tcp", addr, 2*time.Second)
	if e != nil {
		return e
	}
	return c.Close()
}

func Status(root string) (*State, Runtime, error) {
	s, e := loadState(root)
	if e != nil {
		return nil, Runtime{}, e
	}
	rev := s.Current
	if rev == "" {
		rev, e = currentRelease(root)
		if e != nil {
			return s, Runtime{}, e
		}
	}
	r, e := loadRuntime(root, rev)
	return s, r, e
}

func Rollback(ctx context.Context, root string) error {
	s, unlock, e := reopen(root)
	if e != nil {
		return e
	}
	defer unlock()
	if s.Previous == "" {
		return errors.New("no previous release to restore")
	}
	r, e := loadRuntime(root, s.Previous)
	if e != nil {
		return e
	}
	units, e := hostUnits(s, r)
	if e != nil {
		return e
	}
	for _, u := range units {
		if e = writeUnit(u); e != nil {
			return e
		}
		if e = loadUnit(u.Label); e != nil {
			return e
		}
	}
	s.Current, s.Previous = s.Previous, s.Current
	if e = pointer(root, s.Current); e != nil {
		return e
	}
	s.Phase = "rolled_back"
	if e = s.save(); e != nil {
		return e
	}
	return verify(ctx, s)
}

func reopen(root string) (*State, func(), error) {
	s, e := loadState(root)
	if e != nil {
		return nil, nil, e
	}
	return openState(s.Profile)
}

func RunIssuer(root string) error {
	s, e := loadState(root)
	if e != nil {
		return e
	}
	keys, e := loadOrCreateIssuer(root, s.Profile.IssuerURL, "owner", "rn:control")
	if e != nil {
		return e
	}
	ln, e := net.Listen("tcp", s.Profile.IssuerListen)
	if e != nil {
		return e
	}
	defer ln.Close()
	srv := &http.Server{Handler: issuerHandler(keys), ReadHeaderTimeout: 5 * time.Second}
	return srv.Serve(ln)
}

func MintToken(root string) (string, error) {
	s, e := loadState(root)
	if e != nil {
		return "", e
	}
	keys, e := loadOrCreateIssuer(root, s.Profile.IssuerURL, "owner", "rn:control")
	if e != nil {
		return "", e
	}
	return keys.mint(s.Profile.PublicURL+"/mcp", time.Hour)
}

func ProbeExternal(ctx context.Context, root string) error {
	s, e := loadState(root)
	if e != nil {
		return e
	}
	token, e := MintToken(root)
	if e != nil {
		return e
	}
	client := &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return probeEndpoints(ctx, client, s.Profile.PublicURL, s.Profile.IssuerURL, s.Profile.NodeID, token)
}
