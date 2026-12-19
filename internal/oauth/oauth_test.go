package oauth_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/mongorpc/mongorpc/internal/auth"
	"github.com/mongorpc/mongorpc/internal/oauth"
	"github.com/mongorpc/mongorpc/internal/oauth/oauthtest"
)

const resource = "https://db.example.com/mcp"

func newVerifier(t *testing.T, as *oauthtest.Server, mod func(*oauth.Config)) *oauth.Verifier {
	t.Helper()
	cfg := oauth.Config{Issuer: as.URL, Resource: resource}
	if mod != nil {
		mod(&cfg)
	}
	v, err := oauth.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestVerifyKeyTypes(t *testing.T) {
	keys := []*oauthtest.Key{
		oauthtest.NewRSAKey(t, "rsa"),
		oauthtest.NewECKey(t, "ec"),
		oauthtest.NewEdKey(t, "ed"),
	}
	as := oauthtest.New(t, keys...)
	v := newVerifier(t, as, nil)
	for _, k := range keys {
		tok := as.Token(t, k, jwt.MapClaims{"sub": "alice", "aud": resource, "email": "a@example.com", "scope": "read write"})
		p, err := v.Verify(context.Background(), tok)
		if err != nil {
			t.Fatalf("%s: %v", k.ID, err)
		}
		if p.Method != auth.MethodOAuth || p.UserID != "alice" || p.Email != "a@example.com" || p.IsAdmin {
			t.Errorf("%s: principal %+v", k.ID, p)
		}
		if !slices.Equal(p.Scopes, []string{"read", "write"}) {
			t.Errorf("%s: scopes %v", k.ID, p.Scopes)
		}
	}
	// Discovery and keys are fetched once and cached.
	if n := as.JWKSFetches.Load(); n != 1 {
		t.Errorf("JWKS fetched %d times, want 1", n)
	}
}

func TestVerifyRejects(t *testing.T) {
	key := oauthtest.NewRSAKey(t, "k1")
	as := oauthtest.New(t, key)
	other := oauthtest.New(t, oauthtest.NewRSAKey(t, "k1"))
	v := newVerifier(t, as, nil)

	hs := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"iss": as.URL, "sub": "a", "aud": resource, "exp": time.Now().Add(time.Hour).Unix()})
	hsTok, _ := hs.SignedString([]byte("secret"))
	none := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{"iss": as.URL, "sub": "a", "aud": resource, "exp": time.Now().Add(time.Hour).Unix()})
	noneTok, _ := none.SignedString(jwt.UnsafeAllowNoneSignatureType)

	cases := map[string]string{
		"wrong audience":     as.Token(t, key, jwt.MapClaims{"sub": "a", "aud": "https://other.example.com/mcp"}),
		"no audience":        as.Token(t, key, jwt.MapClaims{"sub": "a"}),
		"audience prefix":    as.Token(t, key, jwt.MapClaims{"sub": "a", "aud": "https://db.example.com"}),
		"wrong issuer":       as.Token(t, key, jwt.MapClaims{"sub": "a", "aud": resource, "iss": "https://evil.example.com"}),
		"expired":            as.Token(t, key, jwt.MapClaims{"sub": "a", "aud": resource, "exp": time.Now().Add(-time.Hour).Unix()}),
		"no expiry":          as.Token(t, key, jwt.MapClaims{"sub": "a", "aud": resource, "exp": nil}),
		"no subject":         as.Token(t, key, jwt.MapClaims{"aud": resource}),
		"signed by stranger": other.Token(t, other.Keys()[0], jwt.MapClaims{"sub": "a", "aud": resource, "iss": as.URL}),
		"HS256":              hsTok,
		"alg none":           noneTok,
		"garbage":            "not.a.jwt",
	}
	for name, tok := range cases {
		if _, err := v.Verify(context.Background(), tok); !errors.Is(err, oauth.ErrInvalidToken) {
			t.Errorf("%s: err = %v, want ErrInvalidToken", name, err)
		}
	}
}

func TestVerifyAudience(t *testing.T) {
	key := oauthtest.NewECKey(t, "k")
	as := oauthtest.New(t, key)
	v := newVerifier(t, as, nil)
	for _, aud := range []any{resource, resource + "/", []any{"https://x.example.com", resource}} {
		if _, err := v.Verify(context.Background(), as.Token(t, key, jwt.MapClaims{"sub": "a", "aud": aud})); err != nil {
			t.Errorf("aud %v: %v", aud, err)
		}
	}
	// An explicit audience replaces the resource URL.
	v = newVerifier(t, as, func(c *oauth.Config) { c.Audience = "api://mongorpc" })
	if _, err := v.Verify(context.Background(), as.Token(t, key, jwt.MapClaims{"sub": "a", "aud": "api://mongorpc"})); err != nil {
		t.Errorf("custom audience: %v", err)
	}
	if _, err := v.Verify(context.Background(), as.Token(t, key, jwt.MapClaims{"sub": "a", "aud": resource})); err == nil {
		t.Error("resource audience accepted when a custom audience is set")
	}
}

func TestVerifyScopes(t *testing.T) {
	key := oauthtest.NewRSAKey(t, "k")
	as := oauthtest.New(t, key)
	v := newVerifier(t, as, func(c *oauth.Config) { c.Scopes = []string{"mongorpc"} })

	_, err := v.Verify(context.Background(), as.Token(t, key, jwt.MapClaims{"sub": "a", "aud": resource, "scope": "openid"}))
	if !errors.Is(err, oauth.ErrInsufficientScope) {
		t.Fatalf("err = %v, want ErrInsufficientScope", err)
	}
	for _, claims := range []jwt.MapClaims{
		{"scope": "openid mongorpc"},
		{"scp": []any{"mongorpc", "other"}},
		{"scp": "mongorpc"},
	} {
		claims["sub"], claims["aud"] = "a", resource
		p, err := v.Verify(context.Background(), as.Token(t, key, claims))
		if err != nil {
			t.Errorf("%v: %v", claims, err)
			continue
		}
		if !slices.Contains(p.Scopes, "mongorpc") {
			t.Errorf("%v: scopes %v", claims, p.Scopes)
		}
	}
}

func TestKeyRotation(t *testing.T) {
	old := oauthtest.NewRSAKey(t, "old")
	as := oauthtest.New(t, old)
	v := newVerifier(t, as, nil)
	now := time.Now()
	oauth.SetClock(v, func() time.Time { return now })
	if _, err := v.Verify(context.Background(), as.Token(t, old, jwt.MapClaims{"sub": "a", "aud": resource})); err != nil {
		t.Fatal(err)
	}
	// A token signed with a new key makes the verifier refetch the set,
	// once the minimum interval between refetches has passed.
	rotated := oauthtest.NewECKey(t, "new")
	as.SetKeys(old, rotated)
	now = now.Add(2 * time.Minute)
	if _, err := v.Verify(context.Background(), as.Token(t, rotated, jwt.MapClaims{"sub": "a", "aud": resource})); err != nil {
		t.Fatalf("after rotation: %v", err)
	}
	if n := as.JWKSFetches.Load(); n != 2 {
		t.Errorf("JWKS fetched %d times, want 2", n)
	}
	// Unknown key IDs do not trigger a refetch again right away.
	stranger := oauthtest.NewRSAKey(t, "unknown")
	for range 5 {
		_, _ = v.Verify(context.Background(), as.Token(t, stranger, jwt.MapClaims{"sub": "a", "aud": resource}))
	}
	if n := as.JWKSFetches.Load(); n != 2 {
		t.Errorf("JWKS fetched %d times after unknown kids, want 2", n)
	}
}

func TestSingleKeyWithoutKid(t *testing.T) {
	key := oauthtest.NewEdKey(t, "")
	as := oauthtest.New(t, key)
	v := newVerifier(t, as, nil)
	if _, err := v.Verify(context.Background(), as.Token(t, key, jwt.MapClaims{"sub": "a", "aud": resource})); err != nil {
		t.Fatal(err)
	}
}

func TestExplicitJWKSURL(t *testing.T) {
	key := oauthtest.NewRSAKey(t, "k")
	as := oauthtest.New(t, key)
	// No discovery happens when the JWKS URL is given, so the issuer
	// need not be reachable.
	const issuer = "https://as.invalid"
	v := newVerifier(t, as, func(c *oauth.Config) {
		c.JWKSURL = as.URL + "/jwks"
		c.Issuer = issuer
	})
	if _, err := v.Verify(context.Background(), as.Token(t, key, jwt.MapClaims{"sub": "a", "aud": resource, "iss": issuer})); err != nil {
		t.Fatal(err)
	}
}

func TestNewValidates(t *testing.T) {
	for name, cfg := range map[string]oauth.Config{
		"no issuer":       {Resource: resource},
		"no resource":     {Issuer: "https://as.example.com"},
		"http issuer":     {Issuer: "http://as.example.com", Resource: resource},
		"fragment":        {Issuer: "https://as.example.com", Resource: resource + "#x"},
		"relative":        {Issuer: "https://as.example.com", Resource: "/mcp"},
		"bad scope":       {Issuer: "https://as.example.com", Resource: resource, Scopes: []string{"a b"}},
		"http jwks":       {Issuer: "https://as.example.com", Resource: resource, JWKSURL: "http://keys.example.com"},
		"quoted scope":    {Issuer: "https://as.example.com", Resource: resource, Scopes: []string{`a"`}},
		"query in issuer": {Issuer: "https://as.example.com?x=1", Resource: resource},
		"space in path":   {Issuer: "https://as.example.com", Resource: "https://db.example.com/my%20server/mcp"},
		"brace in path":   {Issuer: "https://as.example.com", Resource: "https://db.example.com/{x}/mcp"},
	} {
		if _, err := oauth.New(cfg); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := oauth.New(oauth.Config{Issuer: "https://as.example.com", Resource: resource, JWKSURL: "https://as.example.com/keys?appid=1"}); err != nil {
		t.Errorf("JWKS URL with query: %v", err)
	}
	if _, err := oauth.New(oauth.Config{Issuer: "http://127.0.0.1:9000", Resource: "http://localhost:50051/mcp"}); err != nil {
		t.Errorf("loopback http: %v", err)
	}
}

func TestMetadata(t *testing.T) {
	as := oauthtest.New(t, oauthtest.NewRSAKey(t, "k"))
	v := newVerifier(t, as, func(c *oauth.Config) { c.Scopes = []string{"mongorpc"} })
	if got, want := v.MetadataPath(), "/.well-known/oauth-protected-resource/mcp"; got != want {
		t.Errorf("MetadataPath = %q, want %q", got, want)
	}
	if got, want := v.MetadataURL(), "https://db.example.com/.well-known/oauth-protected-resource/mcp"; got != want {
		t.Errorf("MetadataURL = %q, want %q", got, want)
	}

	rec := httptest.NewRecorder()
	v.MetadataHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, v.MetadataPath(), nil))
	var meta map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &meta); err != nil {
		t.Fatal(err)
	}
	if meta["resource"] != resource {
		t.Errorf("resource = %v", meta["resource"])
	}
	if s, _ := meta["authorization_servers"].([]any); len(s) != 1 || s[0] != as.URL {
		t.Errorf("authorization_servers = %v", meta["authorization_servers"])
	}
	if s, _ := meta["scopes_supported"].([]any); len(s) != 1 || s[0] != "mongorpc" {
		t.Errorf("scopes_supported = %v", meta["scopes_supported"])
	}
	if rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Error("metadata is not readable cross-origin")
	}

	ch := v.Challenge("insufficient_scope")
	for _, want := range []string{`Bearer `, `error="insufficient_scope"`, `resource_metadata="https://db.example.com/.well-known/oauth-protected-resource/mcp"`, `scope="mongorpc"`} {
		if !strings.Contains(ch, want) {
			t.Errorf("challenge %q lacks %q", ch, want)
		}
	}
	if strings.Contains(v.Challenge(""), "error=") {
		t.Error("challenge without credentials carries an error code")
	}
}

func TestFailedFetchIsThrottled(t *testing.T) {
	key := oauthtest.NewRSAKey(t, "k")
	as := oauthtest.New(t, key)
	// The key set is unreachable: every fetch fails.
	v := newVerifier(t, as, func(c *oauth.Config) { c.JWKSURL = as.URL + "/missing" })
	now := time.Now()
	oauth.SetClock(v, func() time.Time { return now })
	tok := as.Token(t, key, jwt.MapClaims{"sub": "a", "aud": resource})
	for range 3 {
		if _, err := v.Verify(context.Background(), tok); !errors.Is(err, oauth.ErrUnavailable) {
			t.Fatalf("err = %v", err)
		}
	}
	if n := as.MissingFetches.Load(); n != 1 {
		t.Errorf("fetched %d times within the retry interval, want 1", n)
	}
	now = now.Add(2 * time.Minute)
	_, _ = v.Verify(context.Background(), tok)
	if n := as.MissingFetches.Load(); n != 2 {
		t.Errorf("fetched %d times after the retry interval, want 2", n)
	}
}

func TestRedirectToHTTPRefused(t *testing.T) {
	key := oauthtest.NewRSAKey(t, "k")
	as := oauthtest.New(t, key)
	v := newVerifier(t, as, func(c *oauth.Config) { c.JWKSURL = as.URL + "/redirect?to=http://keys.example.com/jwks" })
	_, err := v.Verify(context.Background(), as.Token(t, key, jwt.MapClaims{"sub": "a", "aud": resource}))
	if !errors.Is(err, oauth.ErrUnavailable) || !strings.Contains(err.Error(), "https") {
		t.Fatalf("err = %v, want refused redirect", err)
	}
}

func TestStaleKeysExpire(t *testing.T) {
	key := oauthtest.NewRSAKey(t, "k")
	as := oauthtest.New(t, key)
	v := newVerifier(t, as, nil)
	now := time.Now()
	oauth.SetClock(v, func() time.Time { return now })
	claims := func() jwt.MapClaims {
		return jwt.MapClaims{"sub": "a", "aud": resource, "iat": now.Unix(), "exp": now.Add(time.Hour).Unix()}
	}
	if _, err := v.Verify(context.Background(), as.Token(t, key, claims())); err != nil {
		t.Fatal(err)
	}
	// The key set goes away. Cached keys keep working for a while...
	as.SetJWKSDown(true)
	now = now.Add(2 * time.Hour)
	if _, err := v.Verify(context.Background(), as.Token(t, key, claims())); err != nil {
		t.Fatalf("within grace: %v", err)
	}
	// ...but not indefinitely.
	now = now.Add(48 * time.Hour)
	if _, err := v.Verify(context.Background(), as.Token(t, key, claims())); !errors.Is(err, oauth.ErrUnavailable) {
		t.Fatalf("after grace: err = %v, want ErrUnavailable", err)
	}
}

func TestEmptyKeySetRevokes(t *testing.T) {
	key := oauthtest.NewRSAKey(t, "k")
	as := oauthtest.New(t, key)
	v := newVerifier(t, as, nil)
	now := time.Now()
	oauth.SetClock(v, func() time.Time { return now })
	claims := func() jwt.MapClaims {
		return jwt.MapClaims{"sub": "a", "aud": resource, "iat": now.Unix(), "exp": now.Add(time.Hour).Unix()}
	}
	if _, err := v.Verify(context.Background(), as.Token(t, key, claims())); err != nil {
		t.Fatal(err)
	}
	as.SetKeys()
	now = now.Add(2 * time.Hour)
	if _, err := v.Verify(context.Background(), as.Token(t, key, claims())); !errors.Is(err, oauth.ErrInvalidToken) {
		t.Fatalf("err = %v, want ErrInvalidToken once the key is retired", err)
	}
}
