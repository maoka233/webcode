// Package pki provisions webcode's private, explicitly scoped mTLS identities.
// Device keys are created with their CSRs and never sent to the signer. This is
// not an OAuth issuer, a public CA, or an automatic certificate renewal service.
package pki

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"
)

const MaxPEMBytes = 128 << 10

var namePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
var dnsLabel = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

type Identity struct {
	Role  string   `json:"role"`
	Name  string   `json:"name"`
	Hosts []string `json:"hosts,omitempty"`
}
type Info struct {
	Kind      string            `json:"kind"`
	Identity  *Identity         `json:"identity,omitempty"`
	URI       string            `json:"uri,omitempty"`
	SHA256    string            `json:"sha256_der"`
	Serial    string            `json:"serial,omitempty"`
	NotBefore time.Time         `json:"not_before,omitempty"`
	NotAfter  time.Time         `json:"not_after,omitempty"`
	Files     map[string]string `json:"files,omitempty"`
}

func canonical(id Identity) (Identity, error) {
	if !namePattern.MatchString(id.Name) || (id.Role != "node" && id.Role != "gateway") {
		return id, errors.New("identity requires role node|gateway and a lowercase name (1-32 letters, digits, _ or -)")
	}
	if (id.Role == "gateway" && len(id.Hosts) != 0) || (id.Role == "node" && (len(id.Hosts) == 0 || len(id.Hosts) > 16)) {
		return id, errors.New("nodes require 1-16 explicit DNS/IP SANs; gateways must not request server hostnames")
	}
	hosts := make([]string, 0, len(id.Hosts))
	seen := map[string]bool{}
	for _, host := range id.Hosts {
		if host == "" || strings.TrimSpace(host) != host {
			return id, errors.New("empty or whitespace hostname")
		}
		if ip, err := netip.ParseAddr(host); err == nil {
			if ip.Zone() != "" || ip.IsUnspecified() || ip.IsMulticast() {
				return id, errors.New("SAN must identify a host, not a zone, unspecified or multicast address")
			}
			host = ip.Unmap().String()
		} else {
			host = strings.ToLower(host)
			if len(host) > 253 || strings.HasSuffix(host, ".") {
				return id, errors.New("invalid canonical DNS hostname")
			}
			for _, label := range strings.Split(host, ".") {
				if !dnsLabel.MatchString(label) {
					return id, errors.New("hostname must be a DNS name or IP, not a URL, port, wildcard or path")
				}
			}
		}
		if seen[host] {
			return id, errors.New("duplicate hostname")
		}
		seen[host] = true
		hosts = append(hosts, host)
	}
	slices.Sort(hosts)
	id.Hosts = hosts
	return id, nil
}
func uri(id Identity) *url.URL {
	return &url.URL{Scheme: "spiffe", Host: "rn-next", Path: "/" + id.Role + "/" + id.Name}
}
func subject(id Identity) pkix.Name {
	return pkix.Name{CommonName: "rn-next/" + id.Role + "/" + id.Name}
}
func sans(hosts []string) (dns []string, ips []net.IP) {
	for _, host := range hosts {
		if ip := net.ParseIP(host); ip != nil {
			ips = append(ips, ip)
		} else {
			dns = append(dns, host)
		}
	}
	return
}
func serial() (*big.Int, error) {
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err == nil {
		n.Add(n, big.NewInt(1))
	}
	return n, err
}
func hash(der []byte) string { s := sha256.Sum256(der); return hex.EncodeToString(s[:]) }

// newDir refuses existing destinations, including symlinks. It does not remove
// old keys or overwrite a previous pairing; use a distinct directory to rotate.
func newDir(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) == filepath.VolumeName(path)+string(filepath.Separator) {
		return errors.New("output must be an absolute new private directory")
	}
	if err := os.Mkdir(path, 0700); err != nil {
		return fmt.Errorf("create new private directory: %w", err)
	}
	return nil
}
func create(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	return closeErr
}
func persist(dir string, info Info, files map[string][]byte) (Info, error) {
	if err := newDir(dir); err != nil {
		return Info{}, err
	}
	info.Files = map[string]string{}
	// On I/O failure keep the incomplete directory for inspection; do not hide a
	// partially written key behind automatic deletion or treat it as a success.
	for name, b := range files {
		path := filepath.Join(dir, name)
		if err := create(path, b); err != nil {
			return Info{}, fmt.Errorf("incomplete output in %s: %w", dir, err)
		}
		info.Files[name] = path
	}
	b, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return Info{}, err
	}
	if err = create(filepath.Join(dir, "manifest.json"), append(b, '\n')); err != nil {
		return Info{}, err
	}
	return info, nil
}
func pemData(typ string, data []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: data})
}
func load(path, typ string, private bool) ([]byte, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("PEM path must be absolute")
	}
	st, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, errors.New("PEM must be a regular file, not a symlink or device")
	}
	if private && runtime.GOOS != "windows" && st.Mode().Perm()&0077 != 0 {
		return nil, errors.New("private key must not be accessible to group/other users (0600 required)")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, MaxPEMBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > MaxPEMBytes {
		return nil, errors.New("PEM exceeds size limit")
	}
	block, rest := pem.Decode(b)
	if block == nil || !bytes.HasPrefix(bytes.TrimSpace(b), []byte("-----BEGIN "+typ+"-----")) || block.Type != typ || len(bytes.TrimSpace(rest)) != 0 || len(block.Headers) != 0 {
		return nil, fmt.Errorf("expected exactly one PEM %s block", typ)
	}
	return block.Bytes, nil
}

func Init(dir string, days int) (Info, error) {
	if days < 30 || days > 3650 {
		return Info{}, errors.New("CA lifetime must be 30-3650 days")
	}
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return Info{}, err
	}
	number, err := serial()
	if err != nil {
		return Info{}, err
	}
	now := time.Now().UTC().Truncate(time.Second)
	c := &x509.Certificate{SerialNumber: number, Subject: pkix.Name{CommonName: "webcode private pairing CA"}, NotBefore: now.Add(-5 * time.Minute), NotAfter: now.Add(time.Duration(days) * 24 * time.Hour), IsCA: true, BasicConstraintsValid: true, MaxPathLen: 0, MaxPathLenZero: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign}
	der, err := x509.CreateCertificate(rand.Reader, c, c, public, private)
	if err != nil {
		return Info{}, err
	}
	key, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		return Info{}, err
	}
	return persist(dir, Info{Kind: "private_ca", SHA256: hash(der), Serial: number.Text(16), NotBefore: c.NotBefore, NotAfter: c.NotAfter}, map[string][]byte{"ca.pem": pemData("CERTIFICATE", der), "ca.key": pemData("PRIVATE KEY", key)})
}
func Request(dir string, requested Identity) (Info, error) {
	id, err := canonical(requested)
	if err != nil {
		return Info{}, err
	}
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return Info{}, err
	}
	dns, ips := sans(id.Hosts)
	c := &x509.CertificateRequest{Subject: subject(id), DNSNames: dns, IPAddresses: ips, URIs: []*url.URL{uri(id)}}
	der, err := x509.CreateCertificateRequest(rand.Reader, c, private)
	if err != nil {
		return Info{}, err
	}
	key, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		return Info{}, err
	}
	return persist(dir, Info{Kind: "certificate_request", Identity: &id, URI: uri(id).String(), SHA256: hash(der)}, map[string][]byte{"identity.csr": pemData("CERTIFICATE REQUEST", der), "identity.key": pemData("PRIVATE KEY", key)})
}
func requestIdentity(c *x509.CertificateRequest) (Identity, error) {
	if err := c.CheckSignature(); err != nil {
		return Identity{}, errors.New("CSR signature verification failed")
	}
	if _, ok := c.PublicKey.(ed25519.PublicKey); !ok {
		return Identity{}, errors.New("webcode pairing requires an Ed25519 device public key")
	}
	if len(c.URIs) != 1 || len(c.EmailAddresses) != 0 {
		return Identity{}, errors.New("CSR must contain exactly one webcode identity URI and no email SANs")
	}
	u := c.URIs[0]
	parts := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
	if u.Scheme != "spiffe" || u.Host != "rn-next" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.RawPath != "" || u.Opaque != "" || len(parts) != 2 {
		return Identity{}, errors.New("unexpected CSR identity URI")
	}
	id := Identity{Role: parts[0], Name: parts[1], Hosts: append([]string{}, c.DNSNames...)}
	for _, ip := range c.IPAddresses {
		id.Hosts = append(id.Hosts, ip.String())
	}
	id, err := canonical(id)
	if err != nil {
		return Identity{}, err
	}
	if c.Subject.CommonName != subject(id).CommonName {
		return Identity{}, errors.New("CSR subject does not match requested identity")
	}
	for _, ext := range c.Extensions {
		if !ext.Id.Equal([]int{2, 5, 29, 17}) {
			return Identity{}, errors.New("CSR extensions other than SAN are not accepted")
		}
	}
	return id, nil
}

// Issue requires explicit expected identity AND SANs; it never trusts a CSR to
// decide which machine names the operator intended to authorize.
func Issue(caDir, requestFile, out string, expected Identity, days int) (Info, error) {
	if !filepath.IsAbs(caDir) {
		return Info{}, errors.New("CA directory must be absolute")
	}
	if days < 1 || days > 90 {
		return Info{}, errors.New("leaf certificate lifetime must be 1-90 days")
	}
	expected, err := canonical(expected)
	if err != nil {
		return Info{}, err
	}
	csrDER, err := load(requestFile, "CERTIFICATE REQUEST", false)
	if err != nil {
		return Info{}, err
	}
	csr, err := x509.ParseCertificateRequest(csrDER)
	if err != nil {
		return Info{}, err
	}
	actual, err := requestIdentity(csr)
	if err != nil {
		return Info{}, err
	}
	if expected.Role != actual.Role || expected.Name != actual.Name || !slices.Equal(expected.Hosts, actual.Hosts) {
		return Info{}, errors.New("CSR does not exactly match the approved role, name and hostnames")
	}
	caDER, err := load(filepath.Join(caDir, "ca.pem"), "CERTIFICATE", false)
	if err != nil {
		return Info{}, err
	}
	ca, err := x509.ParseCertificate(caDER)
	if err != nil {
		return Info{}, err
	}
	if !ca.IsCA || !ca.BasicConstraintsValid || ca.KeyUsage&x509.KeyUsageCertSign == 0 || ca.CheckSignatureFrom(ca) != nil {
		return Info{}, errors.New("not a valid self-signed webcode private CA")
	}
	privateDER, err := load(filepath.Join(caDir, "ca.key"), "PRIVATE KEY", true)
	if err != nil {
		return Info{}, err
	}
	parsed, err := x509.ParsePKCS8PrivateKey(privateDER)
	if err != nil {
		return Info{}, err
	}
	private, ok := parsed.(ed25519.PrivateKey)
	if !ok {
		return Info{}, errors.New("CA must have an Ed25519 private key")
	}
	public, ok := ca.PublicKey.(ed25519.PublicKey)
	if !ok || !bytes.Equal(public, private.Public().(ed25519.PublicKey)) {
		return Info{}, errors.New("CA key does not match CA certificate")
	}
	now := time.Now().UTC().Truncate(time.Second)
	until := now.Add(time.Duration(days) * 24 * time.Hour)
	if now.Before(ca.NotBefore) || !now.Before(ca.NotAfter) || until.After(ca.NotAfter) {
		return Info{}, errors.New("requested lifetime is outside the CA validity period")
	}
	number, err := serial()
	if err != nil {
		return Info{}, err
	}
	dns, ips := sans(expected.Hosts)
	eku := x509.ExtKeyUsageServerAuth
	if expected.Role == "gateway" {
		eku = x509.ExtKeyUsageClientAuth
	}
	leaf := &x509.Certificate{SerialNumber: number, Subject: subject(expected), NotBefore: now.Add(-5 * time.Minute), NotAfter: until, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{eku}, DNSNames: dns, IPAddresses: ips, URIs: []*url.URL{uri(expected)}}
	if leaf.NotBefore.Before(ca.NotBefore) {
		leaf.NotBefore = ca.NotBefore
	}
	der, err := x509.CreateCertificate(rand.Reader, leaf, ca, csr.PublicKey, private)
	if err != nil {
		return Info{}, err
	}
	return persist(out, Info{Kind: "certificate", Identity: &expected, URI: uri(expected).String(), SHA256: hash(der), Serial: number.Text(16), NotBefore: leaf.NotBefore, NotAfter: leaf.NotAfter}, map[string][]byte{"identity.pem": pemData("CERTIFICATE", der), "ca.pem": pemData("CERTIFICATE", caDER)})
}

func Inspect(path string) (Info, error) {
	der, err := load(path, "CERTIFICATE", false)
	if err == nil {
		c, err := x509.ParseCertificate(der)
		if err != nil {
			return Info{}, err
		}
		info := Info{Kind: "certificate", SHA256: hash(der), Serial: c.SerialNumber.Text(16), NotBefore: c.NotBefore, NotAfter: c.NotAfter}
		if c.IsCA {
			info.Kind = "private_ca"
		}
		if len(c.URIs) == 1 {
			info.URI = c.URIs[0].String()
		}
		return info, nil
	}
	der, err = load(path, "CERTIFICATE REQUEST", false)
	if err != nil {
		return Info{}, errors.New("inspect accepts one certificate or CSR, never private keys")
	}
	c, err := x509.ParseCertificateRequest(der)
	if err != nil {
		return Info{}, err
	}
	id, err := requestIdentity(c)
	if err != nil {
		return Info{}, err
	}
	return Info{Kind: "certificate_request", Identity: &id, URI: uri(id).String(), SHA256: hash(der)}, nil
}
