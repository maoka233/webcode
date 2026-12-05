package security

import (
	"errors"
	"net"
	"net/url"
	"path"
	"strconv"
	"strings"
)

// LoopbackHTTPURL validates an explicit local transport override. It never
// resolves names: only a literal loopback IP and canonical explicit port qualify.
func LoopbackHTTPURL(raw, expectedPath string) (*url.URL, error) {
	invalid := func() (*url.URL, error) {
		return nil, errors.New("expected canonical HTTP URL with literal loopback IP, explicit port and matching path")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.Host == "" || u.User != nil || u.Opaque != "" ||
		u.Path != expectedPath || !strings.HasPrefix(u.Path, "/") || path.Clean(u.Path) != u.Path ||
		u.RawPath != "" || u.EscapedPath() != u.Path || u.RawQuery != "" || u.ForceQuery ||
		u.Fragment != "" || u.RawFragment != "" || strings.ContainsAny(raw, "?#") || u.String() != raw {
		return invalid()
	}
	host, port, err := net.SplitHostPort(u.Host)
	if err != nil || host != u.Hostname() || u.Host != net.JoinHostPort(host, port) {
		return invalid()
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return invalid()
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
		return invalid()
	}
	return u, nil
}
