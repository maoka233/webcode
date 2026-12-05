// Package sqlitedsn builds SQLite file URIs that are valid on every platform.
package sqlitedsn

import (
	"net/url"
	"path/filepath"
	"strings"
)

// File returns a "file:" URI for an absolute database path followed by the
// given raw query string. SQLite requires absolute paths as file:///path; a
// Windows drive path emitted as file:C:/... is parsed as URI authority "C:".
func File(path, rawQuery string) string {
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return (&url.URL{Scheme: "file", Path: p, RawQuery: rawQuery}).String()
}
