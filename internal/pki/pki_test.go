package pki

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/json"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"webcode/internal/security"
)

type fixture struct {
	root, ca, request string
	id                Identity
	requestInfo       Info
}

func setup(t *testing.T) *fixture {
	t.Helper()
	root := t.TempDir()
	ca := filepath.Join(root, "ca")
	if _, err := Init(ca, 365); err != nil {
		t.Fatal(err)
	}
	id := Identity{Role: "node", Name: "rn", Hosts: []string{"127.0.0.1", "localhost"}}
	req, err := Request(filepath.Join(root, "node-key"), id)
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{root: root, ca: ca, request: req.Files["identity.csr"], id: id, requestInfo: req}
}
func TestCSRPairingWorksWithMutualTLS(t *testing.T) {
	f := setup(t)
	nodeCert, err := Issue(f.ca, f.request, filepath.Join(f.root, "node-signed"), f.id, 30)
	if err != nil {
		t.Fatal(err)
	}
	gid := Identity{Role: "gateway", Name: "main"}
	gkey, err := Request(filepath.Join(f.root, "gateway-key"), gid)
	if err != nil {
		t.Fatal(err)
	}
	gcert, err := Issue(f.ca, gkey.Files["identity.csr"], filepath.Join(f.root, "gateway-signed"), gid, 30)
	if err != nil {
		t.Fatal(err)
	}
	stls, err := security.ServerTLS(nodeCert.Files["identity.pem"], f.requestInfo.Files["identity.key"], nodeCert.Files["ca.pem"], "spiffe://rn-next/gateway/main")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	server.TLS = stls
	server.StartTLS()
	defer server.Close()
	cfg := security.TLSClientConfig{CAFile: gcert.Files["ca.pem"], CertFile: gcert.Files["identity.pem"], KeyFile: gkey.Files["identity.key"], ServerName: "127.0.0.1", ServerURI: "spiffe://rn-next/node/rn"}
	ctls, err := security.ClientTLS(cfg)
	if err != nil {
		t.Fatal(err)
	}
	tr := &http.Transport{TLSClientConfig: ctls}
	defer tr.CloseIdleConnections()
	response, err := (&http.Client{Transport: tr, Timeout: time.Second}).Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 204 {
		t.Fatal(response.Status)
	}
	for _, signed := range []Info{nodeCert, gcert} {
		for name, path := range signed.Files {
			b, e := os.ReadFile(path)
			if e != nil {
				t.Fatal(e)
			}
			if strings.HasSuffix(name, ".key") || bytes.Contains(b, []byte("PRIVATE KEY")) {
				t.Fatal("private material leaked to signer output")
			}
		}
		der, e := load(signed.Files["identity.pem"], "CERTIFICATE", false)
		if e != nil {
			t.Fatal(e)
		}
		cert, e := x509.ParseCertificate(der)
		if e != nil {
			t.Fatal(e)
		}
		if cert.IsCA || cert.KeyUsage != x509.KeyUsageDigitalSignature || len(cert.ExtKeyUsage) != 1 {
			t.Fatal("incorrect leaf privileges")
		}
		if signed.Identity.Role == "node" && cert.ExtKeyUsage[0] != x509.ExtKeyUsageServerAuth {
			t.Fatal("node leaf has client privilege")
		}
		if signed.Identity.Role == "gateway" && cert.ExtKeyUsage[0] != x509.ExtKeyUsageClientAuth {
			t.Fatal("gateway leaf has server privilege")
		}
	}
}
func TestPKIApprovedIdentityMustMatch(t *testing.T) {
	f := setup(t)
	for name, id := range map[string]Identity{
		"wrong_name":  {Role: "node", Name: "wn", Hosts: f.id.Hosts},
		"wrong_hosts": {Role: "node", Name: "rn", Hosts: []string{"other.example"}},
		"wrong_role":  {Role: "gateway", Name: "rn"},
		"extra_hosts": {Role: "node", Name: "rn", Hosts: []string{"127.0.0.1", "localhost", "other.example"}},
	} {
		t.Run(name, func(t *testing.T) {
			out := filepath.Join(f.root, name)
			if _, e := Issue(f.ca, f.request, out, id, 30); e == nil {
				t.Fatal("mismatched CSR approved")
			}
			if _, e := os.Stat(out); !os.IsNotExist(e) {
				t.Fatal("rejected issuance created output")
			}
		})
	}
	// Ordering and case are canonicalized, not mistaken for a different scope.
	if _, err := Issue(f.ca, f.request, filepath.Join(f.root, "canonical"), Identity{Role: "node", Name: "rn", Hosts: []string{"LOCALHOST", "127.0.0.1"}}, 30); err != nil {
		t.Fatal(err)
	}
}
func TestPKIIdentityValidation(t *testing.T) {
	root := t.TempDir()
	for name, id := range map[string]Identity{
		"empty_name": {Role: "node", Hosts: []string{"127.0.0.1"}}, "uppercase_name": {Role: "node", Name: "RN", Hosts: []string{"localhost"}},
		"unknown_role": {Role: "admin", Name: "rn"}, "no_node_hosts": {Role: "node", Name: "rn"}, "gateway_hosts": {Role: "gateway", Name: "main", Hosts: []string{"localhost"}},
		"wildcard": {Role: "node", Name: "rn", Hosts: []string{"*.example.test"}}, "url": {Role: "node", Name: "rn", Hosts: []string{"https://example.test"}},
		"port": {Role: "node", Name: "rn", Hosts: []string{"localhost:7331"}}, "path": {Role: "node", Name: "rn", Hosts: []string{"../node"}},
		"unspecified": {Role: "node", Name: "rn", Hosts: []string{"0.0.0.0"}}, "zone": {Role: "node", Name: "rn", Hosts: []string{"fe80::1%en0"}},
		"duplicate": {Role: "node", Name: "rn", Hosts: []string{"localhost", "LOCALHOST"}}, "bad_dns": {Role: "node", Name: "rn", Hosts: []string{"-host.test"}},
		"space": {Role: "node", Name: "rn", Hosts: []string{"localhost "}}, "trailing_dot": {Role: "node", Name: "rn", Hosts: []string{"host."}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Request(filepath.Join(root, name), id); err == nil {
				t.Fatal("invalid identity accepted")
			}
		})
	}
	if _, err := Request(filepath.Join(root, "ipv6"), Identity{Role: "node", Name: "mac", Hosts: []string{"::1"}}); err != nil {
		t.Fatal(err)
	}
}
func TestPKINeverOverwritesAndPrivateMaterialStaysPrivate(t *testing.T) {
	f := setup(t)
	old, err := os.ReadFile(filepath.Join(f.ca, "ca.key"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = Init(f.ca, 365); err == nil {
		t.Fatal("existing CA overwritten")
	}
	after, _ := os.ReadFile(filepath.Join(f.ca, "ca.key"))
	if !bytes.Equal(old, after) {
		t.Fatal("CA changed")
	}
	keyBefore, _ := os.ReadFile(f.requestInfo.Files["identity.key"])
	if _, err = Request(filepath.Dir(f.request), f.id); err == nil {
		t.Fatal("existing request overwritten")
	}
	keyAfter, _ := os.ReadFile(f.requestInfo.Files["identity.key"])
	if !bytes.Equal(keyBefore, keyAfter) {
		t.Fatal("device key changed")
	}
	signed := filepath.Join(f.root, "signed")
	if _, err = Issue(f.ca, f.request, signed, f.id, 30); err != nil {
		t.Fatal(err)
	}
	if _, err = Issue(f.ca, f.request, signed, f.id, 30); err == nil {
		t.Fatal("existing issuance overwritten")
	}
	for _, path := range []string{filepath.Join(f.ca, "manifest.json"), filepath.Join(filepath.Dir(f.request), "manifest.json"), filepath.Join(signed, "manifest.json")} {
		b, e := os.ReadFile(path)
		if e != nil {
			t.Fatal(e)
		}
		if bytes.Contains(b, []byte("BEGIN")) {
			t.Fatal("manifest contains PEM")
		}
	}
	if runtime.GOOS != "windows" {
		for _, path := range []string{f.ca, filepath.Join(f.ca, "ca.key"), filepath.Dir(f.request), f.requestInfo.Files["identity.key"]} {
			st, e := os.Stat(path)
			if e != nil || st.Mode().Perm()&0077 != 0 {
				t.Fatal("private mode not enforced", path, e)
			}
		}
	}
	if _, err = Init("relative", 365); err == nil {
		t.Fatal("relative private directory accepted")
	}
	if _, err = Inspect(f.requestInfo.Files["identity.key"]); err == nil {
		t.Fatal("inspect accepted private key")
	}
}
func TestPKIInspectAndValidityLimits(t *testing.T) {
	f := setup(t)
	signed, err := Issue(f.ca, f.request, filepath.Join(f.root, "signed"), f.id, 30)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ path, kind string }{{f.request, "certificate_request"}, {signed.Files["identity.pem"], "certificate"}, {filepath.Join(f.ca, "ca.pem"), "private_ca"}} {
		info, e := Inspect(tc.path)
		if e != nil || info.Kind != tc.kind || len(info.SHA256) != 64 {
			t.Fatal("inspect", info, e)
		}
		b, _ := json.Marshal(info)
		if bytes.Contains(b, []byte("PRIVATE KEY")) {
			t.Fatal("private content printed")
		}
	}
	for _, days := range []int{-1, 0, 29, 3651} {
		if _, err := Init(filepath.Join(f.root, "bad-ca"), days); err == nil {
			t.Fatal("CA lifetime accepted", days)
		}
	}
	for _, days := range []int{-1, 0, 91} {
		if _, err := Issue(f.ca, f.request, filepath.Join(f.root, "bad-leaf"), f.id, days); err == nil {
			t.Fatal("leaf lifetime accepted", days)
		}
	}
	short := filepath.Join(f.root, "short-ca")
	if _, err = Init(short, 30); err != nil {
		t.Fatal(err)
	}
	if _, err = Issue(short, f.request, filepath.Join(f.root, "too-long"), f.id, 90); err == nil {
		t.Fatal("certificate exceeds CA lifetime")
	}
}
func TestPKICSRValidation(t *testing.T) {
	f := setup(t)
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := func() *x509.CertificateRequest {
		return &x509.CertificateRequest{Subject: subject(f.id), DNSNames: []string{"localhost"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, URIs: []*url.URL{uri(f.id)}}
	}
	for _, tc := range []struct {
		name   string
		mutate func(*x509.CertificateRequest)
	}{
		{"wrong_cn", func(c *x509.CertificateRequest) { c.Subject.CommonName = "unexpected" }},
		{"email", func(c *x509.CertificateRequest) { c.EmailAddresses = []string{"user@example.test"} }},
		{"multiple_uri", func(c *x509.CertificateRequest) {
			c.URIs = append(c.URIs, uri(Identity{Role: "gateway", Name: "main"}))
		}},
		{"foreign_uri", func(c *x509.CertificateRequest) { c.URIs[0].Host = "other" }},
		{"ca_extension", func(c *x509.CertificateRequest) {
			value, _ := asn1.Marshal(struct{ IsCA bool }{true})
			c.ExtraExtensions = []pkix.Extension{{Id: []int{2, 5, 29, 19}, Critical: true, Value: value}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := template()
			tc.mutate(c)
			der, e := x509.CreateCertificateRequest(rand.Reader, c, key)
			if e != nil {
				t.Fatal(e)
			}
			path := filepath.Join(f.root, tc.name+".csr")
			if e = os.WriteFile(path, pemData("CERTIFICATE REQUEST", der), 0600); e != nil {
				t.Fatal(e)
			}
			if _, e = Issue(f.ca, path, filepath.Join(f.root, tc.name), f.id, 1); e == nil {
				t.Fatal("invalid CSR accepted")
			}
		})
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, template(), key)
	if err != nil {
		t.Fatal(err)
	}
	der[len(der)-1] ^= 1
	corrupt := filepath.Join(f.root, "corrupt.csr")
	os.WriteFile(corrupt, pemData("CERTIFICATE REQUEST", der), 0600)
	if _, err = Issue(f.ca, corrupt, filepath.Join(f.root, "corrupt"), f.id, 1); err == nil {
		t.Fatal("corrupt CSR signature accepted")
	}
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err = x509.CreateCertificateRequest(rand.Reader, template(), ec)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(f.root, "ec.csr")
	os.WriteFile(path, pemData("CERTIFICATE REQUEST", der), 0600)
	if _, err = Issue(f.ca, path, filepath.Join(f.root, "ec"), f.id, 1); err == nil {
		t.Fatal("unsupported key accepted")
	}
}
func TestPKIRejectsInvalidCAAndPEMBoundaries(t *testing.T) {
	f := setup(t)
	other := filepath.Join(f.root, "other")
	Init(other, 365)
	replacement, _ := os.ReadFile(filepath.Join(other, "ca.key"))
	os.WriteFile(filepath.Join(f.ca, "ca.key"), replacement, 0600)
	if _, err := Issue(f.ca, f.request, filepath.Join(f.root, "bad-pair"), f.id, 1); err == nil {
		t.Fatal("mismatched CA key accepted")
	}
	original, _ := os.ReadFile(f.request)
	for name, b := range map[string][]byte{"two-blocks": append(append([]byte{}, original...), original...), "oversize": bytes.Repeat([]byte("x"), MaxPEMBytes+1), "garbage": []byte("not pem")} {
		path := filepath.Join(f.root, name+".csr")
		os.WriteFile(path, b, 0600)
		if _, err := Inspect(path); err == nil {
			t.Fatal("invalid PEM accepted", name)
		}
	}
	if runtime.GOOS != "windows" {
		link := filepath.Join(f.root, "symlink.csr")
		if err := os.Symlink(f.request, link); err != nil {
			t.Fatal(err)
		}
		if _, err := Inspect(link); err == nil {
			t.Fatal("symlink accepted")
		}
		os.Chmod(filepath.Join(other, "ca.key"), 0644)
		if _, err := Issue(other, f.request, filepath.Join(f.root, "public-key-file"), f.id, 1); err == nil {
			t.Fatal("loose private key permissions accepted")
		}
	}
}
func TestPKIRejectsExpiredCA(t *testing.T) {
	f := setup(t)
	for _, future := range []bool{false, true} {
		dir := filepath.Join(f.root, fmt.Sprint("ca-time-", future))
		os.Mkdir(dir, 0700)
		pub, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		notBefore, notAfter := time.Now().Add(-48*time.Hour), time.Now().Add(-24*time.Hour)
		if future {
			notBefore = time.Now().Add(time.Hour)
			notAfter = time.Now().Add(48 * time.Hour)
		}
		c := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test ca"}, NotBefore: notBefore, NotAfter: notAfter, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
		der, err := x509.CreateCertificate(rand.Reader, c, c, pub, key)
		if err != nil {
			t.Fatal(err)
		}
		keyDER, _ := x509.MarshalPKCS8PrivateKey(key)
		os.WriteFile(filepath.Join(dir, "ca.pem"), pemData("CERTIFICATE", der), 0600)
		os.WriteFile(filepath.Join(dir, "ca.key"), pemData("PRIVATE KEY", keyDER), 0600)
		if _, err = Issue(dir, f.request, filepath.Join(dir, "issued"), f.id, 1); err == nil {
			t.Fatal("time-invalid CA used")
		}
	}
}
