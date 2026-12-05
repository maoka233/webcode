package deploy

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

type issuerKeys struct {
	Private ed25519.PrivateKey
	Public  ed25519.PublicKey
	KeyID   string
	Subject string
	Scope   string
	Issuer  string
	mu      sync.Mutex
}

func issuerKeyPath(root string) string { return filepath.Join(root, "issuer", "signing.key") }
func issuerPubPath(root string) string { return filepath.Join(root, "issuer", "jwks.json") }

func loadOrCreateIssuer(root, issuer, subject, scope string) (*issuerKeys, error) {
	if subject == "" {
		subject = "owner"
	}
	if scope == "" {
		scope = "rn:control"
	}
	path := issuerKeyPath(root)
	if _, e := os.Lstat(path); os.IsNotExist(e) {
		if e = os.MkdirAll(filepath.Dir(path), 0700); e != nil {
			return nil, e
		}
		pub, priv, e := ed25519.GenerateKey(rand.Reader)
		if e != nil {
			return nil, e
		}
		kid := randomID()
		if e = atomicFile(path, priv, 0600); e != nil {
			return nil, e
		}
		set := jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: pub, KeyID: kid, Algorithm: "EdDSA", Use: "sig"}}}
		b, e := json.MarshalIndent(set, "", "  ")
		if e != nil {
			return nil, e
		}
		if e = atomicFile(issuerPubPath(root), append(b, '\n'), 0600); e != nil {
			return nil, e
		}
		return &issuerKeys{Private: priv, Public: pub, KeyID: kid, Subject: subject, Scope: scope, Issuer: issuer}, nil
	}
	priv, e := privateRead(path, 128)
	if e != nil {
		return nil, e
	}
	if len(priv) != ed25519.PrivateKeySize {
		return nil, errors.New("issuer signing key is invalid")
	}
	key := ed25519.PrivateKey(append([]byte(nil), priv...))
	pub := key.Public().(ed25519.PublicKey)
	var set jose.JSONWebKeySet
	if e = readJSON(issuerPubPath(root), &set, 32<<10); e != nil {
		return nil, e
	}
	if len(set.Keys) != 1 || set.Keys[0].KeyID == "" {
		return nil, errors.New("issuer JWKS must contain exactly one signing key")
	}
	return &issuerKeys{Private: key, Public: pub, KeyID: set.Keys[0].KeyID, Subject: subject, Scope: scope, Issuer: issuer}, nil
}

func (k *issuerKeys) jwks() jose.JSONWebKeySet {
	return jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: k.Public, KeyID: k.KeyID, Algorithm: "EdDSA", Use: "sig"}}}
}

func (k *issuerKeys) mint(audience string, ttl time.Duration) (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if ttl <= 0 || ttl > 24*time.Hour {
		ttl = time.Hour
	}
	signer, e := jose.NewSigner(jose.SigningKey{Algorithm: jose.EdDSA, Key: jose.JSONWebKey{Key: k.Private, KeyID: k.KeyID}}, (&jose.SignerOptions{}).WithType("at+jwt"))
	if e != nil {
		return "", e
	}
	now := time.Now()
	return jwt.Signed(signer).Claims(jwt.Claims{
		Issuer:   k.Issuer,
		Subject:  k.Subject,
		Audience: jwt.Audience{audience},
		IssuedAt: jwt.NewNumericDate(now),
		Expiry:   jwt.NewNumericDate(now.Add(ttl)),
	}).Claims(map[string]any{"scope": k.Scope}).Serialize()
}

func issuerHandler(k *issuerKeys) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /jwks", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(k.jwks())
	})
	// This embedded endpoint publishes verification keys only. Owner tokens are
	// issued exclusively by the local deploy token command. It is NOT an OAuth
	// authorization server: do not advertise grants or an unauthenticated issuer.
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":   k.Issuer,
			"jwks_uri": k.Issuer + "/jwks",
		})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		http.NotFound(w, r)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok", "role": "issuer"})
	})
	return mux
}

func serveIssuer(addr string, k *issuerKeys) (net.Listener, error) {
	ln, e := net.Listen("tcp", addr)
	if e != nil {
		return nil, e
	}
	srv := &http.Server{Handler: issuerHandler(k), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, IdleTimeout: 30 * time.Second}
	go srv.Serve(ln)
	return ln, nil
}
