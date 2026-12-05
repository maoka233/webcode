// webcode-auth is the single-owner OAuth companion. It can replace the old
// JWKS-only issuer without restarting the MCP node or changing its signing keys.
package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"webcode/internal/oauthserver"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "webcode-auth:", err)
		os.Exit(1)
	}
}
func run(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: webcode-auth init-owner|serve --state ABSOLUTE_DIRECTORY")
	}
	f := flag.NewFlagSet(args[0], flag.ContinueOnError)
	dir := f.String("state", "", "private OAuth state directory")
	issuer := f.String("issuer", "", "canonical HTTPS issuer origin")
	resource := f.String("resource", "", "canonical HTTPS MCP /mcp URL")
	keyPath := f.String("key", "", "existing private Ed25519 signing key (never replaced)")
	jwksPath := f.String("jwks", "", "existing matching public JWKS")
	listen := f.String("listen", "127.0.0.1:7363", "literal loopback listener behind HTTPS tunnel")
	if err := f.Parse(args[1:]); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return errors.New("unexpected arguments")
	}
	if args[0] == "init-owner" {
		path, err := oauthserver.InitOwner(*dir)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(map[string]string{"owner_password_file": path, "note": "Read this file locally; no credential is printed here."})
	}
	if args[0] != "serve" {
		return errors.New("unknown subcommand")
	}
	host, _, err := net.SplitHostPort(*listen)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return errors.New("authorization service must bind a literal loopback IP behind its configured HTTPS origin")
	}
	owner, err := oauthserver.ReadOwner(*dir)
	if err != nil {
		return errors.New("owner credential unavailable; run init-owner locally first")
	}
	key, err := readPrivate(*keyPath, 128)
	if err != nil {
		return err
	}
	if len(key) != ed25519.PrivateKeySize {
		return errors.New("invalid Ed25519 signing key")
	}
	public := ed25519.PrivateKey(key).Public().(ed25519.PublicKey)
	b, err := os.ReadFile(*jwksPath)
	if err != nil || len(b) > 32768 {
		return errors.New("JWKS unavailable or too large")
	}
	var set jose.JSONWebKeySet
	if json.Unmarshal(b, &set) != nil || len(set.Keys) != 1 || set.Keys[0].KeyID == "" {
		return errors.New("expected one public signing key")
	}
	expected, ok := set.Keys[0].Key.(ed25519.PublicKey)
	if !ok || !set.Keys[0].IsPublic() || !bytes.Equal(public, expected) {
		return errors.New("private signing key and JWKS do not match")
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.EdDSA, Key: jose.JSONWebKey{Key: ed25519.PrivateKey(key), KeyID: set.Keys[0].KeyID}}, (&jose.SignerOptions{}).WithType("at+jwt"))
	if err != nil {
		return err
	}
	mint := func(scope string) (string, error) {
		id := make([]byte, 16)
		if _, e := rand.Read(id); e != nil {
			return "", e
		}
		now := time.Now()
		return jwt.Signed(signer).Claims(jwt.Claims{Issuer: *issuer, Subject: "owner", Audience: jwt.Audience{*resource}, IssuedAt: jwt.NewNumericDate(now), Expiry: jwt.NewNumericDate(now.Add(oauthserver.AccessTTL)), ID: base64.RawURLEncoding.EncodeToString(id)}).Claims(map[string]any{"scope": scope}).Serialize()
	}
	auth, err := oauthserver.Open(oauthserver.Config{Directory: *dir, Issuer: *issuer, Resource: *resource, OwnerSecret: owner, JWKS: set, Mint: mint})
	if err != nil {
		return err
	}
	defer auth.Close()
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: auth, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 20 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 32768}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			q, c := context.WithTimeout(context.Background(), 5*time.Second)
			defer c()
			_ = srv.Shutdown(q)
		case <-done:
		}
	}()
	// Deliberately no request/body/credential logging.
	_ = json.NewEncoder(os.Stdout).Encode(map[string]string{"status": "listening", "listen": ln.Addr().String(), "issuer": *issuer})
	err = srv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
func readPrivate(path string, max int64) ([]byte, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return nil, errors.New("private key file unavailable")
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 || st.Size() > max {
		return nil, errors.New("private key file has unsafe permissions or type")
	}
	return os.ReadFile(path)
}
