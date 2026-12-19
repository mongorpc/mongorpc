package middleware

import (
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/mongorpc/mongorpc/internal/auth"
	"github.com/mongorpc/mongorpc/internal/oauth"
	"github.com/mongorpc/mongorpc/internal/oauth/oauthtest"
)

func TestAuthenticate_OAuth(t *testing.T) {
	const resource = "https://db.example.com/mcp"
	key := oauthtest.NewRSAKey(t, "k")
	as := oauthtest.New(t, key)
	v, err := oauth.New(oauth.Config{Issuer: as.URL, Resource: resource, Scopes: []string{"mongorpc"}})
	if err != nil {
		t.Fatal(err)
	}
	cfg := &AuthConfig{JWTSecret: testSecret, OAuth: v}

	tok := as.Token(t, key, jwt.MapClaims{"sub": "alice", "aud": resource, "scope": "mongorpc", "admin": true})
	p, err := authenticate(t, cfg, authCtx("authorization", "Bearer "+tok))
	if err != nil {
		t.Fatalf("OAuth token: %v", err)
	}
	if p.Method != auth.MethodOAuth || p.UserID != "alice" || len(p.Scopes) != 1 {
		t.Fatalf("principal %+v", p)
	}
	if p.IsAdmin {
		t.Fatal("an OAuth token's admin claim granted admin")
	}

	// HS256 tokens still go to the shared secret.
	hs := signToken(t, jwt.SigningMethodHS256, []byte(testSecret), jwt.MapClaims{"sub": "bob", "exp": time.Now().Add(time.Hour).Unix()})
	if p, err := authenticate(t, cfg, authCtx("authorization", "Bearer "+hs)); err != nil || p.Method != auth.MethodJWT {
		t.Fatalf("HS256 token: %+v %v", p, err)
	}

	noScope := as.Token(t, key, jwt.MapClaims{"sub": "alice", "aud": resource})
	if _, err := authenticate(t, cfg, authCtx("authorization", "Bearer "+noScope)); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("missing scope: got %v, want PermissionDenied", err)
	}
	// Keys that cannot be fetched are Unavailable, so clients retry.
	down, err := oauth.New(oauth.Config{Issuer: as.URL, Resource: resource, JWKSURL: as.URL + "/missing"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := authenticate(t, &AuthConfig{OAuth: down}, authCtx("authorization", "Bearer "+tok)); status.Code(err) != codes.Unavailable {
		t.Fatalf("keys unavailable: got %v, want Unavailable", err)
	}

	wrongAud := as.Token(t, key, jwt.MapClaims{"sub": "alice", "aud": "https://other.example.com", "scope": "mongorpc"})
	if _, err := authenticate(t, cfg, authCtx("authorization", "Bearer "+wrongAud)); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("wrong audience: got %v, want Unauthenticated", err)
	}
}
