package deploy

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

func readBinary(path string) ([]byte, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("binary path must be absolute")
	}
	f, e := os.Open(path)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	st, e := f.Stat()
	if e != nil || !st.Mode().IsRegular() {
		return nil, errors.New("binary must be a regular file")
	}
	b, e := io.ReadAll(io.LimitReader(f, (128<<20)+1))
	if e != nil || len(b) < 100 || len(b) > 128<<20 {
		return nil, errors.New("invalid or oversized executable")
	}
	return b, nil
}

func cloudBinary(ctx context.Context, p Profile) ([]byte, error) {
	path := p.Cloudflared
	if path == "" {
		path, _ = exec.LookPath("cloudflared")
	}
	if path != "" {
		if !filepath.IsAbs(path) {
			abs, e := exec.LookPath(path)
			if e != nil {
				return nil, e
			}
			path = abs
		}
		check, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		out, e := exec.CommandContext(check, path, "--version").CombinedOutput()
		version := regexp.MustCompile(`(20[0-9]{2})\.([0-9]+)\.([0-9]+)`).FindString(string(out))
		if e != nil || version == "" {
			return nil, errors.New("cloudflared version could not be verified")
		}
		var year, month int
		parts := strings.Split(version, ".")
		for _, v := range parts[0] {
			year = year*10 + int(v-'0')
		}
		for _, v := range parts[1] {
			month = month*10 + int(v-'0')
		}
		if year < 2025 || (year == 2025 && month < 4) {
			return nil, errors.New("cloudflared 2025.4.0 or newer required for token-file")
		}
		return readBinary(path)
	}
	return downloadCloudflared(ctx)
}

func downloadCloudflared(ctx context.Context) ([]byte, error) {
	client := &http.Client{Timeout: 90 * time.Second}
	request := func(raw string, max int64) ([]byte, error) {
		req, e := http.NewRequestWithContext(ctx, "GET", raw, nil)
		if e != nil {
			return nil, e
		}
		req.Header.Set("User-Agent", "webcode-installer")
		resp, e := client.Do(req)
		if e != nil {
			return nil, errors.New("cloudflared download failed")
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			return nil, errors.New("cloudflared download returned non-200 status")
		}
		b, e := io.ReadAll(io.LimitReader(resp.Body, max+1))
		if e != nil || int64(len(b)) > max {
			return nil, errors.New("cloudflared download incomplete or too large")
		}
		return b, nil
	}
	body, e := request("https://api.github.com/repos/cloudflare/cloudflared/releases/latest", 2<<20)
	if e != nil {
		return nil, e
	}
	var release struct {
		Assets []struct {
			Name   string
			URL    string `json:"browser_download_url"`
			Digest string
			Size   int64
		}
	}
	if json.Unmarshal(body, &release) != nil {
		return nil, errors.New("invalid official release metadata")
	}
	name := "cloudflared-" + runtime.GOOS + "-" + runtime.GOARCH
	if runtime.GOOS == "darwin" {
		name += ".tgz"
	}
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	for _, a := range release.Assets {
		if a.Name != name {
			continue
		}
		if !strings.HasPrefix(a.URL, "https://github.com/cloudflare/cloudflared/releases/download/") || !strings.HasPrefix(a.Digest, "sha256:") || len(a.Digest) != 71 || a.Size <= 0 || a.Size > 100<<20 {
			return nil, errors.New("release must provide an official URL and SHA-256 digest; alternatively supply a verified local cloudflared")
		}
		b, e := request(a.URL, 100<<20)
		if e != nil {
			return nil, e
		}
		if int64(len(b)) != a.Size || "sha256:"+hash(b) != a.Digest {
			return nil, errors.New("cloudflared artifact checksum mismatch")
		}
		if runtime.GOOS != "darwin" {
			return b, nil
		}
		gz, e := gzip.NewReader(bytes.NewReader(b))
		if e != nil {
			return nil, e
		}
		defer gz.Close()
		tr := tar.NewReader(gz)
		for {
			h, e := tr.Next()
			if e == io.EOF {
				break
			}
			if e != nil {
				return nil, e
			}
			if h.Typeflag == tar.TypeReg && filepath.Base(h.Name) == "cloudflared" {
				data, e := io.ReadAll(io.LimitReader(tr, (128<<20)+1))
				if e != nil || len(data) > 128<<20 {
					return nil, errors.New("cloudflared archive entry invalid")
				}
				return data, nil
			}
		}
		return nil, errors.New("official archive contains no cloudflared executable")
	}
	return nil, errors.New("no supported cloudflared asset for this OS/architecture")
}

func writeExecutable(path string, b []byte) error {
	if e := os.MkdirAll(filepath.Dir(path), 0700); e != nil {
		return e
	}
	if e := atomicFile(path, b, 0700); e != nil {
		return e
	}
	return os.Chmod(path, 0700)
}
