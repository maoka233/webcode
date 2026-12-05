package security

import (
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Private gateway-to-node credential; never a user's OAuth or Tunnel token.
const NodeCredentialHeader = "X-Webcode-Node-Token"

type NodeCredential struct{ token string }

// Windows uses file ACLs; Unix credential files must be private (0600).
func ReadPrivateCredential(file string) (string, error) {
	fail := errors.New("credential must be an absolute, private, regular file with one bounded header value")
	if !filepath.IsAbs(file) {
		return "", fail
	}
	st, err := os.Lstat(file)
	if err != nil || !st.Mode().IsRegular() || st.Size() > 4096 || (runtime.GOOS != "windows" && st.Mode().Perm()&0077 != 0) {
		return "", fail
	}
	f, err := os.Open(file)
	if err != nil {
		return "", fail
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil || !os.SameFile(st, actual) {
		return "", fail
	}
	b, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil || len(b) > 4096 {
		return "", fail
	}
	value := strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r")
	if value == "" {
		return "", fail
	}
	for _, r := range value {
		if r < 33 || r > 126 {
			return "", fail
		}
	}
	return value, nil
}
func LoadNodeCredential(file string) (*NodeCredential, error) {
	s, err := ReadPrivateCredential(file)
	if err != nil {
		return nil, err
	}
	return NewNodeCredential(s)
}
func NewNodeCredential(token string) (*NodeCredential, error) {
	b, err := hex.DecodeString(token)
	if err != nil || len(b) != 32 || len(token) != 64 || token != strings.ToLower(token) {
		return nil, errors.New("node credential must be 32 random bytes encoded as 64 lowercase hexadecimal characters")
	}
	return &NodeCredential{token: token}, nil
}
func (c *NodeCredential) Authorize(headers http.Header) { headers.Set(NodeCredentialHeader, c.token) }

// Explicit bad node headers never fall back to OAuth. Identity headers bind the
// authenticated hop to one node instance. No credential reaches business tools.
func (c *NodeCredential) Protect(next, oauth http.Handler, nodeID, instanceID string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		values, present := r.Header[http.CanonicalHeaderKey(NodeCredentialHeader)]
		if !present && oauth != nil {
			oauth.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if c == nil || len(values) != 1 || subtle.ConstantTimeCompare([]byte(values[0]), []byte(c.token)) != 1 {
			http.Error(w, "node authentication required", http.StatusUnauthorized)
			return
		}
		if nodeID == "" || instanceID == "" || len(r.Header.Values("X-RN-Node-ID")) != 1 || len(r.Header.Values("X-RN-Instance-ID")) != 1 || r.Header.Get("X-RN-Node-ID") != nodeID || r.Header.Get("X-RN-Instance-ID") != instanceID {
			http.Error(w, "node_instance_mismatch", http.StatusConflict)
			return
		}
		req := r.Clone(r.Context())
		req.Header = r.Header.Clone()
		for _, h := range []string{NodeCredentialHeader, "Authorization", "Cookie", "Proxy-Authorization", "CF-Access-Client-Id", "CF-Access-Client-Secret", "Cf-Access-Jwt-Assertion"} {
			req.Header.Del(h)
		}
		next.ServeHTTP(w, req)
	})
}
