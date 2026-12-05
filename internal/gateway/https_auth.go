package gateway

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"os"

	"webcode/internal/security"
)

// HTTPSAuthConfig is for ordinary HTTPS/reverse-proxy nodes, including CF
// Tunnel. TLS authenticates the hostname; a separate secret authenticates this
// gateway to the node. It is mutually exclusive with the existing mTLS mode.
type HTTPSAuthConfig struct {
	TokenFile string                  `json:"token_file"`
	CAFile    string                  `json:"ca_file,omitempty"`
	Access    *CloudflareAccessConfig `json:"cloudflare_access,omitempty"`
}
type CloudflareAccessConfig struct {
	ClientIDFile     string `json:"client_id_file"`
	ClientSecretFile string `json:"client_secret_file"`
}
type httpsCredentials struct {
	node                   *security.NodeCredential
	accessID, accessSecret string
}

func loadHTTPSAuth(c *HTTPSAuthConfig) (*tls.Config, *httpsCredentials, error) {
	credential, err := security.LoadNodeCredential(c.TokenFile)
	if err != nil {
		return nil, nil, err
	}
	auth := &httpsCredentials{node: credential}
	tc := &tls.Config{MinVersion: tls.VersionTLS12}
	if c.CAFile != "" {
		roots, err := x509.SystemCertPool()
		if err != nil {
			roots = x509.NewCertPool()
		}
		data, err := os.ReadFile(c.CAFile)
		if err != nil || !roots.AppendCertsFromPEM(data) {
			return nil, nil, errors.New("HTTPS node CA file could not be loaded")
		}
		tc.RootCAs = roots
	}
	if c.Access != nil {
		auth.accessID, err = security.ReadPrivateCredential(c.Access.ClientIDFile)
		if err != nil {
			return nil, nil, errors.New("Cloudflare Access client ID file is invalid")
		}
		auth.accessSecret, err = security.ReadPrivateCredential(c.Access.ClientSecretFile)
		if err != nil {
			return nil, nil, errors.New("Cloudflare Access client secret file is invalid")
		}
	}
	return tc, auth, nil
}
