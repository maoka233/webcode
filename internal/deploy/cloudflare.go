package deploy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"
)

type cfClient struct {
	base, token, email, key string
	http                    *http.Client
}

func newCFToken(token string) *cfClient {
	return &cfClient{base: "https://api.cloudflare.com/client/v4", token: token, http: defaultCFHTTP()}
}
func newCFKey(email, key string) *cfClient {
	return &cfClient{base: "https://api.cloudflare.com/client/v4", email: email, key: key, http: defaultCFHTTP()}
}
func defaultCFHTTP() *http.Client {
	return &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return errors.New("Cloudflare API redirect rejected")
	}}
}
func (c *cfClient) request(ctx context.Context, method, path string, in, out any) error {
	var data []byte
	var e error
	if in != nil {
		data, e = json.Marshal(in)
		if e != nil {
			return e
		}
	}
	req, e := http.NewRequestWithContext(ctx, method, c.base+path, bytes.NewReader(data))
	if e != nil {
		return e
	}
	if c.email != "" && c.key != "" {
		req.Header.Set("X-Auth-Email", c.email)
		req.Header.Set("X-Auth-Key", c.key)
	} else {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	req.Header.Set("Content-Type", "application/json")
	res, e := c.http.Do(req)
	if e != nil {
		return errors.New("Cloudflare API transport failed; a write may have succeeded, resume the SAME installation")
	}
	defer res.Body.Close()
	body, e := io.ReadAll(io.LimitReader(res.Body, (2<<20)+1))
	if e != nil || len(body) > 2<<20 {
		return errors.New("Cloudflare API response invalid or oversized")
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return fmt.Errorf("Cloudflare API %s returned HTTP %d", method, res.StatusCode)
	}
	var envelope struct {
		Success    bool            `json:"success"`
		Result     json.RawMessage `json:"result"`
		ResultInfo struct {
			TotalCount int `json:"total_count"`
		} `json:"result_info"`
	}
	if json.Unmarshal(body, &envelope) != nil || !envelope.Success {
		return errors.New("Cloudflare API did not confirm success")
	}
	if envelope.ResultInfo.TotalCount > 100 {
		return errors.New("Cloudflare listing is incomplete; refusing ambiguous resource selection")
	}
	if out != nil && json.Unmarshal(envelope.Result, out) != nil {
		return errors.New("Cloudflare API result shape unexpected")
	}
	return nil
}

type ingress struct {
	Hostname      string         `json:"hostname,omitempty"`
	Service       string         `json:"service"`
	OriginRequest map[string]any `json:"originRequest,omitempty"`
}
type cfConfig struct {
	Ingress []ingress `json:"ingress"`
}

func desiredConfig(p Profile, r Runtime) cfConfig {
	origin := map[string]any{"httpHostHeader": p.host(), "connectTimeout": 10}
	if r.OriginCA != "" {
		origin["caPool"] = r.OriginCA
		origin["originServerName"] = "127.0.0.1"
	}
	issuerOrigin := map[string]any{"httpHostHeader": p.issuerHost(), "connectTimeout": 10}
	app := r.Origin
	if app == "" {
		app = "http://" + p.Listen
	}
	iss := r.IssuerOrigin
	if iss == "" {
		iss = "http://" + p.IssuerListen
	}
	return cfConfig{Ingress: []ingress{
		{Hostname: p.host(), Service: app, OriginRequest: origin},
		{Hostname: p.issuerHost(), Service: iss, OriginRequest: issuerOrigin},
		{Service: "http_status:404"},
	}}
}

func configHash(c cfConfig) string {
	b, _ := json.Marshal(c)
	return hash(b)
}

func provision(ctx context.Context, s *State, r Runtime) (string, error) {
	if s.Profile.Tunnel.Mode == "token" {
		return secret(s.Profile.Tunnel.TokenFile)
	}
	c, e := managementClient(s.Profile)
	if e != nil {
		return "", e
	}
	return provisionWith(ctx, s, r, c)
}

func managementClient(p Profile) (*cfClient, error) {
	if p.Tunnel.APITokenFile != "" {
		tok, e := secret(p.Tunnel.APITokenFile)
		if e != nil {
			return nil, e
		}
		return newCFToken(tok), nil
	}
	key, e := secret(p.Tunnel.APIKeyFile)
	if e != nil {
		return nil, e
	}
	return newCFKey(p.Tunnel.APIEmail, key), nil
}

func provisionWith(ctx context.Context, s *State, r Runtime, c *cfClient) (string, error) {
	p := s.Profile
	account := "/accounts/" + p.Tunnel.AccountID + "/cfd_tunnel"
	var zone struct {
		Name, Status string
		Account      struct {
			ID string `json:"id"`
		} `json:"account"`
	}
	if e := c.request(ctx, "GET", "/zones/"+p.Tunnel.ZoneID, nil, &zone); e != nil {
		return "", e
	}
	if zone.Account.ID != p.Tunnel.AccountID || zone.Status != "active" {
		return "", errors.New("hostname/zone/account mismatch or inactive zone; nothing published")
	}
	for _, host := range []string{p.host(), p.issuerHost()} {
		if !(host == zone.Name || strings.HasSuffix(host, "."+zone.Name)) {
			return "", errors.New("hostname/zone/account mismatch or inactive zone; nothing published")
		}
	}
	if s.TunnelName == "" {
		s.TunnelName = p.Application + "-" + p.Name + "-" + s.InstallationID
		if e := s.save(); e != nil {
			return "", e
		}
	}
	type tunnel struct {
		ID, Name  string
		ConfigSrc string     `json:"config_src"`
		DeletedAt *time.Time `json:"deleted_at"`
	}
	if s.TunnelID == "" {
		var items []tunnel
		if e := c.request(ctx, "GET", account+"?is_deleted=false&name="+url.QueryEscape(s.TunnelName)+"&per_page=100", nil, &items); e != nil {
			return "", e
		}
		exact := []tunnel{}
		for _, v := range items {
			if v.Name == s.TunnelName && v.DeletedAt == nil {
				exact = append(exact, v)
			}
		}
		if len(exact) > 1 {
			return "", errors.New("ambiguous matching tunnels; manual reconciliation required")
		}
		var selected tunnel
		if len(exact) == 1 {
			selected = exact[0]
		} else {
			s.Phase = "creating_tunnel"
			if e := s.save(); e != nil {
				return "", e
			}
			if e := c.request(ctx, "POST", account, map[string]any{"name": s.TunnelName, "config_src": "cloudflare"}, &selected); e != nil {
				return "", e
			}
		}
		if !uuidRE.MatchString(selected.ID) || selected.Name != s.TunnelName || (selected.ConfigSrc != "" && selected.ConfigSrc != "cloudflare") {
			return "", errors.New("tunnel identity or management mode mismatch")
		}
		s.TunnelID = selected.ID
		if e := s.save(); e != nil {
			return "", e
		}
	}
	var own tunnel
	if e := c.request(ctx, "GET", account+"/"+s.TunnelID, nil, &own); e != nil {
		return "", e
	}
	if own.ID != s.TunnelID || own.Name != s.TunnelName || own.DeletedAt != nil {
		return "", errors.New("stored tunnel was deleted or changed; refusing to adopt another")
	}
	desired := desiredConfig(p, r)
	wantHash := configHash(desired)
	var current struct {
		Config cfConfig `json:"config"`
	}
	if e := c.request(ctx, "GET", account+"/"+s.TunnelID+"/configurations", nil, &current); e != nil {
		return "", e
	}
	gotHash := configHash(current.Config)
	if gotHash != wantHash {
		empty := len(current.Config.Ingress) == 0 || (len(current.Config.Ingress) == 1 && current.Config.Ingress[0].Service == "http_status:404")
		if !empty && (s.IngressHash == "" || s.IngressHash != gotHash) {
			return "", errors.New("owned tunnel configuration changed outside installer; preserve it and reconcile before updating")
		}
		s.Phase = "configuring_tunnel"
		if e := s.save(); e != nil {
			return "", e
		}
		if e := c.request(ctx, "PUT", account+"/"+s.TunnelID+"/configurations", map[string]any{"config": desired}, nil); e != nil {
			return "", e
		}
	}
	s.IngressHash = wantHash
	if e := s.save(); e != nil {
		return "", e
	}
	target := s.TunnelID + ".cfargotunnel.com"
	dnsID, e := ensureDNS(ctx, c, s, p.host(), target, &s.DNSID)
	if e != nil {
		return "", e
	}
	s.DNSID = dnsID
	issuerDNS, e := ensureDNS(ctx, c, s, p.issuerHost(), target, &s.IssuerDNSID)
	if e != nil {
		return "", e
	}
	s.IssuerDNSID = issuerDNS
	if e := s.save(); e != nil {
		return "", e
	}
	var token string
	if e := c.request(ctx, "GET", account+"/"+s.TunnelID+"/token", nil, &token); e != nil {
		return "", e
	}
	if len(token) < 16 || strings.ContainsAny(token, "\r\n\t ") {
		return "", errors.New("Cloudflare returned an invalid connector token")
	}
	return token, nil
}

func ensureDNS(ctx context.Context, c *cfClient, s *State, hostname, target string, stored *string) (string, error) {
	p := s.Profile
	var records []struct {
		ID, Name, Type, Content string
		Proxied                 bool
	}
	dnsPath := "/zones/" + p.Tunnel.ZoneID + "/dns_records"
	if e := c.request(ctx, "GET", dnsPath+"?name="+url.QueryEscape(hostname)+"&per_page=100", nil, &records); e != nil {
		return "", e
	}
	if len(records) > 1 {
		return "", errors.New("hostname has multiple existing records; no DNS overwritten")
	}
	if len(records) == 1 {
		v := records[0]
		if v.Name != hostname || v.Type != "CNAME" || strings.TrimSuffix(v.Content, ".") != target || !v.Proxied {
			return "", errors.New("hostname is already used by another record; no DNS overwritten")
		}
		return v.ID, nil
	}
	s.Phase = "creating_dns"
	if e := s.save(); e != nil {
		return "", e
	}
	var record struct {
		ID string `json:"id"`
	}
	if e := c.request(ctx, "POST", dnsPath, map[string]any{"type": "CNAME", "name": hostname, "content": target, "proxied": true, "ttl": 1, "comment": "managed by " + p.Application + " install " + s.InstallationID}, &record); e != nil {
		return "", e
	}
	return record.ID, nil
}

func saveTunnelToken(s *State, token string) error {
	return atomicFile(filepath.Join(s.Profile.Directory, "tunnel.token"), []byte(token+"\n"), 0600)
}
