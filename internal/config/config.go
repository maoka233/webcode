// Package config loads bounded strict configuration before any listener starts.
package config

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"webcode/internal/gateway"
	"webcode/internal/security"
	"webcode/internal/transport"
)

type ServerTLS struct {
	CertFile     string `json:"cert_file"`
	KeyFile      string `json:"key_file"`
	ClientCAFile string `json:"client_ca_file,omitempty"`
	ClientURI    string `json:"client_uri,omitempty"`
}
type Settings struct {
	NodeAuthFile   string                `json:"node_auth_file,omitempty"`
	DirectLinkFile string                `json:"direct_link_file,omitempty"`
	TLS            *ServerTLS            `json:"tls,omitempty"`
	OAuth          *security.OAuthConfig `json:"oauth,omitempty"`
	JWKSCAFile     string                `json:"jwks_ca_file,omitempty"`
	AllowedHost    string                `json:"allowed_host,omitempty"`
	Gateway        *gateway.Config       `json:"gateway,omitempty"`
}

func Load(path string) (Settings, error) {
	var c Settings
	if path == "" {
		return c, nil
	}
	if !filepath.IsAbs(path) {
		return c, errors.New("configuration path must be absolute")
	}
	f, err := os.Open(path)
	if err != nil {
		return c, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if err != nil {
		return c, err
	}
	if len(b) > 1<<20 {
		return c, errors.New("configuration exceeds 1 MiB")
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err = d.Decode(&c); err != nil {
		return c, err
	}
	var extra any
	if d.Decode(&extra) != io.EOF {
		return c, errors.New("configuration must contain exactly one JSON object")
	}
	if bytes.Equal(bytes.TrimSpace(b), []byte("null")) {
		return c, errors.New("configuration must be an object")
	}
	resolve := func(p *string) {
		if *p != "" && !filepath.IsAbs(*p) {
			*p = filepath.Join(filepath.Dir(path), *p)
		}
	}
	if c.TLS != nil {
		resolve(&c.TLS.CertFile)
		resolve(&c.TLS.KeyFile)
		resolve(&c.TLS.ClientCAFile)
	}
	resolve(&c.JWKSCAFile)
	resolve(&c.DirectLinkFile)
	resolve(&c.NodeAuthFile)
	if c.Gateway != nil {
		for i := range c.Gateway.Nodes {
			if a := c.Gateway.Nodes[i].HTTPSAuth; a != nil {
				resolve(&a.TokenFile)
				resolve(&a.CAFile)
				if a.Access != nil {
					resolve(&a.Access.ClientIDFile)
					resolve(&a.Access.ClientSecretFile)
				}
			}
			if tls := c.Gateway.Nodes[i].TLS; tls != nil {
				resolve(&tls.CAFile)
				resolve(&tls.CertFile)
				resolve(&tls.KeyFile)
			}
		}
	}
	return c, nil
}
func (c Settings) HTTPOptions() (transport.HTTPOptions, *tls.Config, error) {
	var o transport.HTTPOptions
	var t *tls.Config
	var err error
	if c.TLS != nil {
		t, err = security.ServerTLS(c.TLS.CertFile, c.TLS.KeyFile, c.TLS.ClientCAFile, c.TLS.ClientURI)
		if err != nil {
			return o, nil, err
		}
		if t == nil {
			return o, nil, errors.New("empty TLS configuration")
		}
	}
	if c.JWKSCAFile != "" && c.OAuth == nil {
		return o, nil, errors.New("jwks_ca_file requires oauth")
	}
	if c.OAuth != nil {
		var client *http.Client
		if c.JWKSCAFile != "" {
			roots, err := x509.SystemCertPool()
			if err != nil {
				roots = x509.NewCertPool()
			}
			data, err := os.ReadFile(c.JWKSCAFile)
			if err != nil {
				return o, nil, err
			}
			if !roots.AppendCertsFromPEM(data) {
				return o, nil, errors.New("JWKS CA file has no certificates")
			}
			tr := http.DefaultTransport.(*http.Transport).Clone()
			tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}
			client = &http.Client{Transport: tr}
		}
		o.OAuth, err = security.NewResourceServer(*c.OAuth, client)
		if err != nil {
			return o, nil, err
		}
		u, _ := url.Parse(c.OAuth.Resource)
		o.AllowedHost = u.Host
	}
	if c.AllowedHost != "" {
		u, err := url.Parse("https://" + c.AllowedHost)
		if err != nil || u.Host != c.AllowedHost || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || strings.ContainsAny(c.AllowedHost, " \t\n\r") {
			return o, nil, errors.New("allowed_host must be a single canonical host with optional port")
		}
		if o.AllowedHost != "" && !strings.EqualFold(o.AllowedHost, c.AllowedHost) {
			return o, nil, errors.New("allowed_host conflicts with OAuth resource")
		}
		o.AllowedHost = c.AllowedHost
	}
	if c.NodeAuthFile != "" {
		if c.Gateway != nil || o.AllowedHost == "" {
			return o, nil, errors.New("node_auth_file requires a node server with an explicit allowed_host, not a gateway")
		}
		o.NodeCredential, err = security.LoadNodeCredential(c.NodeAuthFile)
		if err != nil {
			return o, nil, err
		}
	}
	if c.DirectLinkFile != "" {
		// An additive owner URL, never an implicit switch making /mcp public.
		if o.OAuth == nil {
			return o, nil, errors.New("direct_link_file requires the existing OAuth endpoint")
		}
		o.DirectLink, err = security.LoadDirectLink(c.DirectLinkFile)
		if err != nil {
			return o, nil, err
		}
	}
	o.MutualTLS = t != nil && t.ClientAuth == tls.RequireAndVerifyClientCert
	return o, t, nil
}
func ValidateBind(address string, o transport.HTTPOptions, t *tls.Config) error {
	if err := security.CheckListener(address, t, o.OAuth != nil || o.NodeCredential != nil); err != nil {
		return err
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if host != "localhost" && (ip == nil || !ip.IsLoopback()) && o.AllowedHost == "" {
		return errors.New("non-loopback listener requires an explicit canonical allowed_host")
	}
	return nil
}
