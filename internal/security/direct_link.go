package security

import (
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// DirectLink is an explicitly enabled, owner-held URL credential. It does not
// change the OAuth resource: only /direct/<256-bit-secret>/mcp uses this mode.
// The credential has no expiry and must be persisted outside the application.
type DirectLink struct{ token string }

func LoadDirectLink(file string) (*DirectLink, error) {
	if !filepath.IsAbs(file) {
		return nil, errors.New("direct_link_file must be absolute")
	}
	f, err := os.Open(file)
	if err != nil {
		return nil, errors.New("cannot open direct link credential file")
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 || st.Size() > 128 {
		return nil, errors.New("direct link credential must be a private regular file (0600)")
	}
	b, err := io.ReadAll(io.LimitReader(f, 130))
	if err != nil {
		return nil, errors.New("cannot read direct link credential")
	}
	return NewDirectLink(strings.TrimSpace(string(b)))
}

func NewDirectLink(token string) (*DirectLink, error) {
	b, err := hex.DecodeString(token)
	if len(token) != 64 || err != nil || len(b) != 32 || token != strings.ToLower(token) {
		return nil, errors.New("direct link credential must be 64 lowercase hexadecimal characters generated from 32 random bytes")
	}
	return &DirectLink{token: token}, nil
}

// Protect checks the exact capability path before passing a sanitized request
// to MCP. Wrong/disabled/noncanonical paths are 404, never redirects or OAuth
// challenges. The URL is a credential: do not expose it to backend logs.
func (d *DirectLink) Protect(next http.Handler) http.Handler {
	crossOrigin := http.NewCrossOriginProtection().Handler(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Robots-Tag", "noindex, nofollow")
		const prefix = "/direct/"
		const suffix = "/mcp"
		p := r.URL.Path
		validShape := len(p) == len(prefix)+64+len(suffix) && strings.HasPrefix(p, prefix) && strings.HasSuffix(p, suffix)
		if d == nil || !validShape || r.URL.RawPath != "" || r.URL.RawQuery != "" || r.URL.ForceQuery {
			http.NotFound(w, r)
			return
		}
		if subtle.ConstantTimeCompare([]byte(p[len(prefix):len(prefix)+64]), []byte(d.token)) != 1 {
			http.NotFound(w, r)
			return
		}
		// MCP validates a supplied Origin on every method, including GET.
		if origins, present := r.Header["Origin"]; present {
			if len(origins) != 1 {
				http.Error(w, "invalid origin", http.StatusForbidden)
				return
			}
			u, err := url.Parse(origins[0])
			if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || !strings.EqualFold(u.Host, r.Host) {
				http.Error(w, "invalid origin", http.StatusForbidden)
				return
			}
		}
		copy := r.Clone(r.Context())
		u := *r.URL
		u.Path, u.RawPath, u.RawQuery, u.ForceQuery = "/mcp", "", "", false
		copy.URL, copy.RequestURI = &u, "/mcp"
		copy.Header = r.Header.Clone()
		copy.Header.Del("Referer")
		crossOrigin.ServeHTTP(w, copy)
	})
}
