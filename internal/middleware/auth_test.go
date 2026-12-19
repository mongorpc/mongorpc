package middleware

import (
	"context"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/mongorpc/mongorpc/internal/auth"
)

const testSecret = "test-secret-at-least-32-bytes-long!!"

func signToken(t *testing.T, method jwt.SigningMethod, key interface{}, claims jwt.MapClaims) string {
	t.Helper()
	s, err := jwt.NewWithClaims(method, claims).SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func authCtx(kv ...string) context.Context {
	return metadata.NewIncomingContext(context.Background(), metadata.Pairs(kv...))
}

func authenticate(t *testing.T, cfg *AuthConfig, ctx context.Context) (*auth.Principal, error) {
	t.Helper()
	out, err := NewAuthenticator(cfg).Authenticate(ctx, "/mongorpc.v1.MongoRPC/GetDocument")
	if err != nil {
		return nil, err
	}
	return auth.FromContext(out), nil
}

func TestAuthenticate_JWT(t *testing.T) {
	cfg := &AuthConfig{JWTSecret: testSecret, JWTIssuer: "issuer", JWTAudience: "mongorpc"}
	future := time.Now().Add(time.Hour).Unix()
	valid := jwt.MapClaims{"sub": "u1", "email": "u1@example.com", "iss": "issuer", "aud": "mongorpc", "exp": future, "tenant": "acme"}

	p, err := authenticate(t, cfg, authCtx("authorization", "Bearer "+signToken(t, jwt.SigningMethodHS256, []byte(testSecret), valid)))
	if err != nil {
		t.Fatalf("valid token: %v", err)
	}
	if p.UserID != "u1" || p.Email != "u1@example.com" || p.IsAdmin || p.Method != auth.MethodJWT || p.Claims["tenant"] != "acme" {
		t.Fatalf("unexpected principal: %+v", p)
	}

	admin := jwt.MapClaims{"sub": "root", "iss": "issuer", "aud": "mongorpc", "exp": future, "admin": true}
	p, err = authenticate(t, cfg, authCtx("authorization", "Bearer "+signToken(t, jwt.SigningMethodHS256, []byte(testSecret), admin)))
	if err != nil || !p.IsAdmin {
		t.Fatalf("admin claim: %+v %v", p, err)
	}

	with := func(k string, v interface{}) jwt.MapClaims {
		c := jwt.MapClaims{}
		for kk, vv := range valid {
			c[kk] = vv
		}
		if v == nil {
			delete(c, k)
		} else {
			c[k] = v
		}
		return c
	}
	bad := map[string]string{
		"wrong secret":   signToken(t, jwt.SigningMethodHS256, []byte("another-secret-another-secret-123"), valid),
		"expired":        signToken(t, jwt.SigningMethodHS256, []byte(testSecret), with("exp", time.Now().Add(-time.Hour).Unix())),
		"no exp":         signToken(t, jwt.SigningMethodHS256, []byte(testSecret), with("exp", nil)),
		"no subject":     signToken(t, jwt.SigningMethodHS256, []byte(testSecret), with("sub", nil)),
		"wrong issuer":   signToken(t, jwt.SigningMethodHS256, []byte(testSecret), with("iss", "evil")),
		"wrong audience": signToken(t, jwt.SigningMethodHS256, []byte(testSecret), with("aud", "other")),
		"alg none":       signToken(t, jwt.SigningMethodNone, jwt.UnsafeAllowNoneSignatureType, valid),
		"garbage":        "not-a-jwt",
	}
	for name, tok := range bad {
		t.Run(name, func(t *testing.T) {
			_, err := authenticate(t, cfg, authCtx("authorization", "Bearer "+tok))
			if status.Code(err) != codes.Unauthenticated {
				t.Fatalf("got %v, want Unauthenticated", err)
			}
		})
	}

	// Bearer tokens are rejected when no secret is configured.
	_, err = authenticate(t, &AuthConfig{APIKeys: []string{"k"}}, authCtx("authorization", "Bearer "+signToken(t, jwt.SigningMethodHS256, []byte(testSecret), valid)))
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("no secret: got %v", err)
	}
}

func TestAuthenticate_APIKeyCarriesNoIdentity(t *testing.T) {
	cfg := &AuthConfig{APIKeys: []string{"k1"}}
	p, err := authenticate(t, cfg, authCtx("x-api-key", "k1", "x-is-admin", "true", "x-user-id", "alice"))
	if err != nil {
		t.Fatal(err)
	}
	if p.Method != auth.MethodAPIKey || p.UserID != "" || p.IsAdmin {
		t.Fatalf("API key principal took identity from headers: %+v", p)
	}
	if _, err := authenticate(t, cfg, authCtx("x-api-key", "nope")); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("bad key: %v", err)
	}
}

func TestAuthenticate_AdminKey(t *testing.T) {
	cfg := &AuthConfig{AdminKey: "ak", AdminSecret: "as", AllowAnonymous: true}
	p, err := authenticate(t, cfg, authCtx("x-admin-key", "ak", "x-admin-secret", "as"))
	if err != nil || !p.IsAdmin || p.Method != auth.MethodAdminKey {
		t.Fatalf("admin: %+v %v", p, err)
	}
	for _, md := range [][]string{
		{"x-admin-key", "ak", "x-admin-secret", "wrong"},
		{"x-admin-key", "ak"},
	} {
		if _, err := authenticate(t, cfg, authCtx(md...)); status.Code(err) != codes.Unauthenticated {
			t.Fatalf("%v: got %v", md, err)
		}
	}
	// Admin headers are rejected when admin credentials are not configured.
	if _, err := authenticate(t, &AuthConfig{AllowAnonymous: true}, authCtx("x-admin-key", "", "x-admin-secret", "")); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("unconfigured admin: got %v", err)
	}
}

func TestAuthenticate_Anonymous(t *testing.T) {
	p, err := authenticate(t, &AuthConfig{AllowAnonymous: true}, authCtx("x-is-admin", "true"))
	if err != nil || p != nil {
		t.Fatalf("anonymous allowed: %+v %v", p, err)
	}
	if _, err := authenticate(t, &AuthConfig{APIKeys: []string{"k"}}, context.Background()); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("anonymous required: got %v", err)
	}
}
