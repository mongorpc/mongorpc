// Package oauthtest runs a fake OAuth authorization server for tests: it
// publishes discovery metadata and a JWKS, and mints signed access tokens.
package oauthtest

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// Key is a signing key published by the server.
type Key struct {
	ID     string
	Method jwt.SigningMethod
	Signer crypto.Signer
}

// NewRSAKey returns a 2048-bit RS256 key.
func NewRSAKey(t testing.TB, id string) *Key {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return &Key{ID: id, Method: jwt.SigningMethodRS256, Signer: k}
}

// NewECKey returns a P-256 ES256 key.
func NewECKey(t testing.TB, id string) *Key {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return &Key{ID: id, Method: jwt.SigningMethodES256, Signer: k}
}

// NewEdKey returns an Ed25519 EdDSA key.
func NewEdKey(t testing.TB, id string) *Key {
	t.Helper()
	_, k, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return &Key{ID: id, Method: jwt.SigningMethodEdDSA, Signer: k}
}

// Server is a fake authorization server.
type Server struct {
	URL string
	// JWKSFetches counts requests for the key set.
	JWKSFetches atomic.Int32
	// MissingFetches counts requests for /missing, which always fails.
	MissingFetches atomic.Int32

	mu       sync.Mutex
	keys     []*Key
	jwksDown bool
}

// New starts a server publishing keys. It is closed when the test ends.
func New(t testing.TB, keys ...*Key) *Server {
	t.Helper()
	s := &Server{keys: keys}
	mux := http.NewServeMux()
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	s.URL = ts.URL
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                           s.URL,
			"authorization_endpoint":           s.URL + "/authorize",
			"token_endpoint":                   s.URL + "/token",
			"jwks_uri":                         s.URL + "/jwks",
			"response_types_supported":         []string{"code"},
			"code_challenge_methods_supported": []string{"S256"},
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		s.JWKSFetches.Add(1)
		s.mu.Lock()
		down := s.jwksDown
		s.mu.Unlock()
		if down {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(s.jwks())
	})
	mux.HandleFunc("/redirect", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, r.URL.Query().Get("to"), http.StatusFound)
	})
	mux.HandleFunc("/missing", func(w http.ResponseWriter, _ *http.Request) {
		s.MissingFetches.Add(1)
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	})
	return s
}

// Keys returns the published keys.
func (s *Server) Keys() []*Key {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*Key(nil), s.keys...)
}

// SetJWKSDown makes the key set endpoint fail (or recover).
func (s *Server) SetJWKSDown(down bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jwksDown = down
}

// SetKeys replaces the published keys, as in a key rotation.
func (s *Server) SetKeys(keys ...*Key) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.keys = keys
}

func (s *Server) jwks() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	b64 := base64.RawURLEncoding.EncodeToString
	pad := func(b []byte, n int) []byte { return append(make([]byte, n-len(b)), b...) }
	out := []map[string]any{}
	for _, k := range s.keys {
		j := map[string]any{"kid": k.ID, "use": "sig", "alg": k.Method.Alg()}
		switch pub := k.Signer.Public().(type) {
		case *rsa.PublicKey:
			j["kty"], j["n"], j["e"] = "RSA", b64(pub.N.Bytes()), b64(big.NewInt(int64(pub.E)).Bytes())
		case *ecdsa.PublicKey:
			raw, _ := pub.Bytes() // 0x04 || X || Y
			size := (len(raw) - 1) / 2
			j["kty"], j["crv"] = "EC", pub.Curve.Params().Name
			j["x"], j["y"] = b64(pad(raw[1:1+size], size)), b64(pad(raw[1+size:], size))
		case ed25519.PublicKey:
			j["kty"], j["crv"], j["x"] = "OKP", "Ed25519", b64(pub)
		}
		out = append(out, j)
	}
	return map[string]any{"keys": out}
}

// Token signs claims with key. Unless claims set them, iss is the
// server's URL, exp is an hour from now and iat is now.
func (s *Server) Token(t testing.TB, key *Key, claims jwt.MapClaims) string {
	t.Helper()
	c := jwt.MapClaims{
		"iss": s.URL,
		"iat": time.Now().Unix(),
		"exp": time.Now().Add(time.Hour).Unix(),
	}
	for k, v := range claims {
		if v == nil {
			delete(c, k)
			continue
		}
		c[k] = v
	}
	tok := jwt.NewWithClaims(key.Method, c)
	if key.ID != "" {
		tok.Header["kid"] = key.ID
	}
	str, err := tok.SignedString(key.Signer)
	if err != nil {
		t.Fatal(err)
	}
	return str
}
