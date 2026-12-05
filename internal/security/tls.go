package security

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
)

// TLSClientConfig is independent of incoming OAuth credentials. A dedicated
// client certificate authenticates the gateway to one explicitly pinned node.
type TLSClientConfig struct {
	CAFile     string `json:"ca_file"`
	CertFile   string `json:"cert_file"`
	KeyFile    string `json:"key_file"`
	ServerName string `json:"server_name"`
	ServerURI  string `json:"server_uri"`
}

func certPool(path string) (*x509.CertPool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(data) {
		return nil, errors.New("CA file contains no certificates")
	}
	return pool, nil
}
func hasURI(state tls.ConnectionState, uri string) bool {
	if len(state.VerifiedChains) == 0 || len(state.PeerCertificates) == 0 {
		return false
	}
	for _, u := range state.PeerCertificates[0].URIs {
		if u.String() == uri {
			return true
		}
	}
	return false
}
func ClientTLS(c TLSClientConfig) (*tls.Config, error) {
	if c.CAFile == "" || c.CertFile == "" || c.KeyFile == "" || c.ServerName == "" || c.ServerURI == "" {
		return nil, errors.New("node TLS requires CA, dedicated client certificate/key, server_name and server_uri")
	}
	roots, err := certPool(c.CAFile)
	if err != nil {
		return nil, err
	}
	pair, err := tls.LoadX509KeyPair(c.CertFile, c.KeyFile)
	if err != nil {
		return nil, err
	}
	return &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: roots, Certificates: []tls.Certificate{pair}, ServerName: c.ServerName,
		VerifyConnection: func(s tls.ConnectionState) error {
			if !hasURI(s, c.ServerURI) {
				return errors.New("node certificate identity mismatch")
			}
			return nil
		},
	}, nil
}
func ServerTLS(cert, key, clientCA, clientURI string) (*tls.Config, error) {
	if cert == "" && key == "" && clientCA == "" && clientURI == "" {
		return nil, nil
	}
	if cert == "" || key == "" {
		return nil, errors.New("TLS certificate and key are both required")
	}
	pair, err := tls.LoadX509KeyPair(cert, key)
	if err != nil {
		return nil, err
	}
	c := &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{pair}}
	if (clientCA == "") != (clientURI == "") {
		return nil, errors.New("client CA and allowed client URI must be configured together")
	}
	if clientCA != "" {
		c.ClientCAs, err = certPool(clientCA)
		if err != nil {
			return nil, err
		}
		c.ClientAuth = tls.RequireAndVerifyClientCert
		c.VerifyConnection = func(s tls.ConnectionState) error {
			if !hasURI(s, clientURI) {
				return errors.New("gateway certificate identity not authorized")
			}
			return nil
		}
	}
	return c, nil
}
func CheckListener(address string, tlsConfig *tls.Config, oauthEnabled bool) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	loopback := host == "localhost" || (ip != nil && ip.IsLoopback())
	if loopback {
		return nil
	}
	if tlsConfig == nil {
		return errors.New("non-loopback listener requires TLS; no plaintext public remote execution")
	}
	mtls := tlsConfig.ClientAuth == tls.RequireAndVerifyClientCert
	if !oauthEnabled && !mtls {
		return fmt.Errorf("non-loopback listener requires OAuth or mutual TLS")
	}
	return nil
}
