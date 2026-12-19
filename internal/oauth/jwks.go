package oauth

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"sync"
	"time"
)

// maxJWKSBytes bounds the size of a key set document.
const maxJWKSBytes = 1 << 20

// jwk is one JSON Web Key (RFC 7517). Only the public members used for
// signature verification are read.
type jwk struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	// RSA
	N string `json:"n"`
	E string `json:"e"`
	// EC and OKP
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

// maxKeyAge bounds how long keys are trusted past their refresh time when
// refreshing keeps failing, so a retired key is not trusted forever.
const maxKeyAge = 24 * time.Hour

// errNoKeys means no key set could be fetched.
var errNoKeys = errors.New("signing keys are not available")

// keySet fetches and caches the authorization server's signing keys.
//
// Keys are fetched on first use, refreshed after refreshInterval, and
// refetched early when a token names a key ID the cache does not hold (key
// rotation), at most once per minRefetch so that tokens with made-up key IDs
// cannot make the server hammer the authorization server.
type keySet struct {
	// url returns the JWKS URL, discovering it on first use if needed.
	url             func(context.Context) (string, error)
	client          *http.Client
	refreshInterval time.Duration
	minRefetch      time.Duration
	now             func() time.Time

	mu        sync.Mutex
	keys      map[string]crypto.PublicKey
	fetchedAt time.Time
	lastTry   time.Time
}

// key returns the public key for kid. An empty kid matches the only key in
// a single-key set.
func (s *keySet) key(ctx context.Context, kid string) (crypto.PublicKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	stale := s.keys == nil || now.Sub(s.fetchedAt) > s.refreshInterval
	if !stale {
		if k, ok := s.lookup(kid); ok {
			return k, nil
		}
	}
	// Refetch when the cache is stale or the key is unknown, but at most
	// once per minRefetch, so an unreachable server or made-up key IDs do
	// not turn every request into a fetch. The first fetch always runs.
	if s.lastTry.IsZero() || now.Sub(s.lastTry) >= s.minRefetch {
		s.lastTry = now
		keys, err := s.fetch(ctx)
		if err != nil {
			if s.keys == nil {
				return nil, fmt.Errorf("%w: %v", errNoKeys, err)
			}
			// Keep serving the keys we have if the server is briefly down.
		} else {
			s.keys, s.fetchedAt = keys, now
		}
	}
	if s.keys != nil && now.Sub(s.fetchedAt) > s.refreshInterval+maxKeyAge {
		// Refreshing has failed for too long; stop trusting the old keys.
		s.keys = nil
	}
	if s.keys == nil {
		return nil, errNoKeys
	}
	if k, ok := s.lookup(kid); ok {
		return k, nil
	}
	return nil, fmt.Errorf("no signing key with kid %q", kid)
}

func (s *keySet) lookup(kid string) (crypto.PublicKey, bool) {
	if kid == "" {
		if len(s.keys) == 1 {
			for _, k := range s.keys {
				return k, true
			}
		}
		return nil, false
	}
	k, ok := s.keys[kid]
	return k, ok
}

func (s *keySet) fetch(ctx context.Context) (map[string]crypto.PublicKey, error) {
	u, err := s.url(ctx)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch JWKS: %w", err)
	}
	defer func() {
		// The body has been read; a close error changes nothing.
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch JWKS: %s", resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxJWKSBytes+1))
	if err != nil {
		return nil, fmt.Errorf("fetch JWKS: %w", err)
	}
	if len(body) > maxJWKSBytes {
		return nil, errors.New("fetch JWKS: document too large")
	}
	return parseJWKS(body)
}

// parseJWKS returns the signature keys in a JWK Set, by key ID. Keys of
// unsupported types, and keys marked for encryption, are skipped.
func parseJWKS(data []byte) (map[string]crypto.PublicKey, error) {
	var set struct {
		Keys []jwk `json:"keys"`
	}
	if err := json.Unmarshal(data, &set); err != nil {
		return nil, fmt.Errorf("parse JWKS: %w", err)
	}
	keys := make(map[string]crypto.PublicKey, len(set.Keys))
	for _, k := range set.Keys {
		if k.Use != "" && k.Use != "sig" {
			continue
		}
		pub, err := k.publicKey()
		if err != nil {
			continue
		}
		keys[k.Kid] = pub
	}
	// An empty set is a valid answer: the issuer has retired every key we
	// could use, so none are trusted any more.
	return keys, nil
}

func (k jwk) publicKey() (crypto.PublicKey, error) {
	switch k.Kty {
	case "RSA":
		n, err := b64int(k.N)
		if err != nil {
			return nil, err
		}
		e, err := b64int(k.E)
		if err != nil {
			return nil, err
		}
		if n.BitLen() < 2048 {
			return nil, errors.New("RSA key shorter than 2048 bits")
		}
		if !e.IsInt64() || e.Int64() < 3 || e.Int64() >= 1<<31 {
			return nil, errors.New("bad RSA exponent")
		}
		return &rsa.PublicKey{N: n, E: int(e.Int64())}, nil
	case "EC":
		var curve elliptic.Curve
		switch k.Crv {
		case "P-256":
			curve = elliptic.P256()
		case "P-384":
			curve = elliptic.P384()
		case "P-521":
			curve = elliptic.P521()
		default:
			return nil, fmt.Errorf("unsupported curve %q", k.Crv)
		}
		x, err := b64bytes(k.X)
		if err != nil {
			return nil, err
		}
		y, err := b64bytes(k.Y)
		if err != nil {
			return nil, err
		}
		size := (curve.Params().BitSize + 7) / 8
		if len(x) != size || len(y) != size {
			return nil, errors.New("bad EC coordinate length")
		}
		// Uncompressed point encoding; ParseUncompressedPublicKey checks
		// that the point is on the curve.
		point := append(append([]byte{4}, x...), y...)
		return ecdsa.ParseUncompressedPublicKey(curve, point)
	case "OKP":
		if k.Crv != "Ed25519" {
			return nil, fmt.Errorf("unsupported curve %q", k.Crv)
		}
		x, err := b64bytes(k.X)
		if err != nil {
			return nil, err
		}
		if len(x) != ed25519.PublicKeySize {
			return nil, errors.New("bad Ed25519 key length")
		}
		return ed25519.PublicKey(x), nil
	default:
		return nil, fmt.Errorf("unsupported key type %q", k.Kty)
	}
}

func b64bytes(s string) ([]byte, error) {
	if s == "" {
		return nil, errors.New("missing key member")
	}
	return base64.RawURLEncoding.DecodeString(s)
}

func b64int(s string) (*big.Int, error) {
	b, err := b64bytes(s)
	if err != nil {
		return nil, err
	}
	return new(big.Int).SetBytes(b), nil
}
