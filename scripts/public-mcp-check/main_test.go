package main

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestLoadEndpointRequiresPrivateCanonicalOwnerFile(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "url.txt")
	o := options{URLFile: file, Host: "wb.example", Report: filepath.Join(root, "report.json"), Parent: root}
	good := "https://wb.example/direct/" + strings.Repeat("ab", 32) + "/mcp\n"
	if err := os.WriteFile(file, []byte(good), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := loadEndpoint(o)
	if err != nil || got != strings.TrimSpace(good) {
		t.Fatal("valid private URL rejected")
	}
	for _, bad := range []string{
		"http://wb.example/direct/" + strings.Repeat("ab", 32) + "/mcp",
		"https://other.example/direct/" + strings.Repeat("ab", 32) + "/mcp",
		"https://wb.example/direct/short/mcp",
		strings.TrimSpace(good) + "?token=x",
		strings.TrimSpace(good) + "#fragment",
		strings.TrimSpace(good) + "/",
	} {
		if e := os.WriteFile(file, []byte(bad), 0600); e != nil {
			t.Fatal(e)
		}
		if _, e := loadEndpoint(o); e == nil {
			t.Fatal("noncanonical endpoint accepted")
		}
	}
	if err := os.WriteFile(file, []byte(good), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(file, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadEndpoint(o); err == nil {
		t.Fatal("publicly readable URL file accepted")
	}
	if err := os.Chmod(file, 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link.txt")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	o.URLFile = link
	if _, err := loadEndpoint(o); err == nil {
		t.Fatal("symlink credential accepted")
	}
}

func TestObservedTransportPreservesDefaultClientIdentity(t *testing.T) {
	received := make(chan http.Header, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { received <- r.Header.Clone(); w.WriteHeader(204) }))
	defer server.Close()
	tr := &observedTransport{base: http.DefaultTransport}
	request, err := http.NewRequest("GET", server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	before := request.Header.Clone()
	response, err := tr.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	header := <-received
	if header.Get("User-Agent") != "Go-http-client/1.1" || header.Get("Authorization") != "" || header.Get("Cookie") != "" {
		t.Fatal("unexpected HTTP identity")
	}
	if !reflect.DeepEqual(request.Header, before) || tr.count != 1 || tr.ua != 0 || tr.auth != 0 || tr.cookies != 0 {
		t.Fatal("transport modified headers or miscounted")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestObservedTransportNeverEchoesSecretURLOnError(t *testing.T) {
	const secret = "test-private-capability-not-a-production-key"
	tr := &observedTransport{base: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("request https://wb.example/" + secret + " failed")
	})}
	r, _ := http.NewRequest("GET", "https://wb.example/"+secret, nil)
	_, err := tr.RoundTrip(r)
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Fatal("transport error disclosed capability")
	}
}

func TestObservedTransportAccountsForUnexpectedCredentials(t *testing.T) {
	tr := &observedTransport{base: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 204, Body: io.NopCloser(strings.NewReader(""))}, nil
	})}
	r, _ := http.NewRequest("GET", "https://wb.example", nil)
	r.Header.Set("Authorization", "test-authorization")
	r.Header.Set("Cookie", "test-cookie")
	r.Header.Set("User-Agent", "test-override")
	res, err := tr.RoundTrip(r)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if tr.auth != 1 || tr.cookies != 1 || tr.ua != 1 {
		t.Fatal("unexpected credentials not detected")
	}
}
