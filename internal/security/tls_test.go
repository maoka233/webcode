package security

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type testPKI struct {
	root                                             string
	ca                                               *x509.Certificate
	key                                              ed25519.PrivateKey
	caFile, nodeCert, nodeKey, clientCert, clientKey string
}

func pemFile(t *testing.T, path, typ string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: data}), 0600); err != nil {
		t.Fatal(err)
	}
}
func newTestPKI(t *testing.T) *testPKI {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "webcode test-only CA"}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign}
	der, err := x509.CreateCertificate(rand.Reader, template, template, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	p := &testPKI{root: root, ca: ca, key: key, caFile: filepath.Join(root, "ca.pem")}
	pemFile(t, p.caFile, "CERTIFICATE", der)
	p.nodeCert, p.nodeKey = p.issue(t, "node", "spiffe://rn-next/node/dev-node", true)
	p.clientCert, p.clientKey = p.issue(t, "gateway", "spiffe://rn-next/gateway/main", false)
	return p
}
func (p *testPKI) issue(t *testing.T, name, identity string, server bool) (string, string) {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		t.Fatal(err)
	}
	uri, err := url.Parse(identity)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: name}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, URIs: []*url.URL{uri}}
	if server {
		template.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		template.DNSNames = []string{"localhost"}
		template.IPAddresses = []net.IP{net.ParseIP("127.0.0.1")}
	} else {
		template.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	}
	der, err := x509.CreateCertificate(rand.Reader, template, p.ca, pub, p.key)
	if err != nil {
		t.Fatal(err)
	}
	private, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPath, keyPath := filepath.Join(p.root, name+".pem"), filepath.Join(p.root, name+".key")
	pemFile(t, certPath, "CERTIFICATE", der)
	pemFile(t, keyPath, "PRIVATE KEY", private)
	return certPath, keyPath
}
func (p *testPKI) clientConfig() TLSClientConfig {
	return TLSClientConfig{CAFile: p.caFile, CertFile: p.clientCert, KeyFile: p.clientKey, ServerName: "localhost", ServerURI: "spiffe://rn-next/node/dev-node"}
}
func mtlsServer(t *testing.T, p *testPKI) *httptest.Server {
	t.Helper()
	cfg, err := ServerTLS(p.nodeCert, p.nodeKey, p.caFile, "spiffe://rn-next/gateway/main")
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	s.Config.ErrorLog = log.New(io.Discard, "", 0)
	s.TLS = cfg
	s.StartTLS()
	t.Cleanup(s.Close)
	return s
}
func doTLS(t *testing.T, address string, c *tls.Config) error {
	t.Helper()
	tr := &http.Transport{TLSClientConfig: c}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 3 * time.Second}
	res, err := client.Get(address)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 204 {
		t.Fatalf("unexpected authenticated response %d", res.StatusCode)
	}
	return nil
}
func TestMutualTLSActualHandshake(t *testing.T) {
	p := newTestPKI(t)
	s := mtlsServer(t, p)
	client, err := ClientTLS(p.clientConfig())
	if err != nil {
		t.Fatal(err)
	}
	if err = doTLS(t, s.URL, client); err != nil {
		t.Fatal("valid pair failed", err)
	}
	t.Run("missing_client_certificate", func(t *testing.T) {
		c := client.Clone()
		c.Certificates = nil
		if doTLS(t, s.URL, c) == nil {
			t.Fatal("anonymous client accepted")
		}
	})
	t.Run("wrong_client_identity", func(t *testing.T) {
		cert, key := p.issue(t, "other-client", "spiffe://rn-next/gateway/other", false)
		c := p.clientConfig()
		c.CertFile, c.KeyFile = cert, key
		cfg, err := ClientTLS(c)
		if err != nil {
			t.Fatal(err)
		}
		if doTLS(t, s.URL, cfg) == nil {
			t.Fatal("wrong gateway identity accepted")
		}
	})
	t.Run("wrong_node_identity", func(t *testing.T) {
		c := p.clientConfig()
		c.ServerURI = "spiffe://rn-next/node/wn"
		cfg, err := ClientTLS(c)
		if err != nil {
			t.Fatal(err)
		}
		if doTLS(t, s.URL, cfg) == nil {
			t.Fatal("wrong node identity accepted")
		}
	})
	t.Run("wrong_hostname", func(t *testing.T) {
		c := p.clientConfig()
		c.ServerName = "another.invalid"
		cfg, err := ClientTLS(c)
		if err != nil {
			t.Fatal(err)
		}
		if doTLS(t, s.URL, cfg) == nil {
			t.Fatal("hostname was not verified")
		}
	})
	t.Run("different_node_ca", func(t *testing.T) {
		other := newTestPKI(t)
		c := p.clientConfig()
		c.CAFile = other.caFile
		cfg, err := ClientTLS(c)
		if err != nil {
			t.Fatal(err)
		}
		if doTLS(t, s.URL, cfg) == nil {
			t.Fatal("untrusted node accepted")
		}
	})
	t.Run("different_client_ca", func(t *testing.T) {
		other := newTestPKI(t)
		c := p.clientConfig()
		c.CertFile, c.KeyFile = other.clientCert, other.clientKey
		cfg, err := ClientTLS(c)
		if err != nil {
			t.Fatal(err)
		}
		if doTLS(t, s.URL, cfg) == nil {
			t.Fatal("untrusted gateway accepted")
		}
	})
}
func TestTLSConfigurationValidation(t *testing.T) {
	p := newTestPKI(t)
	for name, change := range map[string]func(*TLSClientConfig){
		"no_ca": func(c *TLSClientConfig) { c.CAFile = "" }, "no_cert": func(c *TLSClientConfig) { c.CertFile = "" }, "no_key": func(c *TLSClientConfig) { c.KeyFile = "" }, "no_name": func(c *TLSClientConfig) { c.ServerName = "" }, "no_identity": func(c *TLSClientConfig) { c.ServerURI = "" }, "bad_ca": func(c *TLSClientConfig) { c.CAFile = p.clientKey },
	} {
		t.Run(name, func(t *testing.T) {
			c := p.clientConfig()
			change(&c)
			if _, err := ClientTLS(c); err == nil {
				t.Fatal("incomplete client TLS accepted")
			}
		})
	}
	for _, args := range [][4]string{{p.nodeCert, "", "", ""}, {"", p.nodeKey, "", ""}, {p.nodeCert, p.nodeKey, p.caFile, ""}, {p.nodeCert, p.nodeKey, "", "spiffe://rn-next/gateway/main"}} {
		if _, err := ServerTLS(args[0], args[1], args[2], args[3]); err == nil {
			t.Fatal("incomplete server TLS accepted")
		}
	}
	if cfg, err := ServerTLS("", "", "", ""); err != nil || cfg != nil {
		t.Fatal("loopback no-TLS configuration rejected")
	}
}
func TestPublicListenerRequiresAuthenticationAndTLS(t *testing.T) {
	p := newTestPKI(t)
	mtls, err := ServerTLS(p.nodeCert, p.nodeKey, p.caFile, "spiffe://rn-next/gateway/main")
	if err != nil {
		t.Fatal(err)
	}
	tlsOnly, err := ServerTLS(p.nodeCert, p.nodeKey, "", "")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, address string
		tls           *tls.Config
		oauth, want   bool
	}{
		{"loopback", "127.0.0.1:7331", nil, false, true}, {"ipv6_loopback", "[::1]:7331", nil, false, true}, {"localhost", "localhost:7331", nil, false, true},
		{"plain_public", "0.0.0.0:7331", nil, false, false}, {"oauth_without_tls", "0.0.0.0:7331", nil, true, false}, {"tls_without_auth", "0.0.0.0:7331", tlsOnly, false, false},
		{"mutual_tls", "0.0.0.0:7331", mtls, false, true}, {"oauth_with_tls", "0.0.0.0:7331", tlsOnly, true, true}, {"invalid_address", "7331", nil, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := CheckListener(tc.address, tc.tls, tc.oauth) == nil; got != tc.want {
				t.Fatalf("allowed=%v want=%v", got, tc.want)
			}
		})
	}
}
