// Package middleware provides gRPC interceptors for MongoRPC.
package middleware

import (
	"context"
	"crypto/subtle"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/mongorpc/mongorpc/internal/auth"
	"github.com/mongorpc/mongorpc/internal/oauth"
)

// AuthConfig holds authentication configuration.
type AuthConfig struct {
	// APIKeys is a list of valid API keys. An API key authenticates a
	// service, not a user: it carries no user identity and no admin rights.
	APIKeys []string
	// JWTSecret is the HMAC secret used to verify bearer tokens (HS256/384/512).
	// Bearer tokens are rejected when it is empty.
	JWTSecret string
	// JWTIssuer, when set, must match the token's "iss" claim.
	JWTIssuer string
	// JWTAudience, when set, must be present in the token's "aud" claim.
	JWTAudience string
	// OAuth, when set, accepts access tokens signed with an asymmetric
	// algorithm by an external OAuth authorization server (see package
	// oauth). HS-signed tokens are still checked against JWTSecret.
	OAuth *oauth.Verifier
	// AdminKey and AdminSecret authenticate an admin caller through the
	// x-admin-key and x-admin-secret headers. Both must be set to enable it.
	AdminKey    string
	AdminSecret string
	// AllowAnonymous lets requests that present no credentials through
	// without a principal. Requests that present a bad credential are
	// always rejected.
	AllowAnonymous bool
	// SkipMethods are methods that don't require authentication.
	SkipMethods []string
}

// Authenticator verifies credentials and resolves the caller's principal.
type Authenticator struct {
	config *AuthConfig
	skip   map[string]bool
	now    func() time.Time
}

// NewAuthenticator creates an Authenticator from config.
func NewAuthenticator(config *AuthConfig) *Authenticator {
	skip := make(map[string]bool, len(config.SkipMethods))
	for _, m := range config.SkipMethods {
		skip[m] = true
	}
	return &Authenticator{config: config, skip: skip, now: time.Now}
}

// Authenticate verifies the credentials in ctx's metadata and returns a
// context carrying the verified principal. Anonymous callers get ctx back
// unchanged when AllowAnonymous is set.
func (a *Authenticator) Authenticate(ctx context.Context, fullMethod string) (context.Context, error) {
	if a.skip[fullMethod] {
		return ctx, nil
	}

	md, _ := metadata.FromIncomingContext(ctx)

	// Admin key/secret.
	adminKeys, adminSecrets := md.Get("x-admin-key"), md.Get("x-admin-secret")
	if len(adminKeys) > 0 || len(adminSecrets) > 0 {
		if len(adminKeys) == 0 || len(adminSecrets) == 0 || !a.validAdmin(adminKeys[0], adminSecrets[0]) {
			return nil, status.Error(codes.Unauthenticated, "invalid admin credentials")
		}
		return auth.WithPrincipal(ctx, &auth.Principal{Method: auth.MethodAdminKey, UserID: "admin", IsAdmin: true}), nil
	}

	// API key.
	if apiKeys := md.Get("x-api-key"); len(apiKeys) > 0 {
		if !validateAPIKey(apiKeys[0], a.config.APIKeys) {
			return nil, status.Error(codes.Unauthenticated, "invalid API key")
		}
		slog.Debug("API key authentication successful", "method", fullMethod)
		return auth.WithPrincipal(ctx, &auth.Principal{Method: auth.MethodAPIKey}), nil
	}

	// Bearer token.
	if authHeaders := md.Get("authorization"); len(authHeaders) > 0 {
		token, found := strings.CutPrefix(authHeaders[0], "Bearer ")
		if !found {
			return nil, status.Error(codes.Unauthenticated, "unsupported authorization scheme")
		}
		p, err := a.verifyBearer(ctx, token)
		if errors.Is(err, oauth.ErrInsufficientScope) {
			slog.Debug("OAuth token lacks required scope", "method", fullMethod, "error", err)
			return nil, status.Error(codes.PermissionDenied, "insufficient scope")
		}
		if errors.Is(err, oauth.ErrUnavailable) {
			slog.Warn("OAuth signing keys unavailable", "method", fullMethod, "error", err)
			return nil, status.Error(codes.Unavailable, "authorization server keys unavailable")
		}
		if err != nil {
			slog.Debug("JWT authentication failed", "method", fullMethod, "error", err)
			return nil, status.Error(codes.Unauthenticated, "invalid token")
		}
		slog.Debug("JWT authentication successful", "method", fullMethod, "user", p.UserID)
		return auth.WithPrincipal(ctx, p), nil
	}

	if a.config.AllowAnonymous {
		return ctx, nil
	}
	return nil, status.Error(codes.Unauthenticated, "authentication required")
}

func (a *Authenticator) validAdmin(key, secret string) bool {
	if a.config.AdminKey == "" || a.config.AdminSecret == "" {
		return false
	}
	keyOK := subtle.ConstantTimeCompare([]byte(key), []byte(a.config.AdminKey)) == 1
	secretOK := subtle.ConstantTimeCompare([]byte(secret), []byte(a.config.AdminSecret)) == 1
	return keyOK && secretOK
}

// verifyBearer verifies a bearer token. Tokens signed with an HMAC
// algorithm are checked against the shared JWT secret; any other token goes
// to the OAuth verifier, when one is configured. Each verifier accepts only
// its own algorithms, so a token cannot be steered to the weaker check.
func (a *Authenticator) verifyBearer(ctx context.Context, token string) (*auth.Principal, error) {
	if a.config.OAuth != nil && !isHMAC(token) {
		return a.config.OAuth.Verify(ctx, token)
	}
	return a.verifyJWT(token)
}

// isHMAC reports whether the token's header names an HS* algorithm.
func isHMAC(token string) bool {
	t, _, err := jwt.NewParser().ParseUnverified(token, jwt.MapClaims{})
	if err != nil {
		return false
	}
	alg, _ := t.Header["alg"].(string)
	return strings.HasPrefix(alg, "HS")
}

// verifyJWT checks the token's signature and registered claims and maps
// its claims onto a principal. Admin rights come only from a signed
// "admin": true claim.
func (a *Authenticator) verifyJWT(token string) (*auth.Principal, error) {
	if a.config.JWTSecret == "" {
		return nil, errors.New("JWT authentication is not configured")
	}

	opts := []jwt.ParserOption{
		jwt.WithValidMethods([]string{"HS256", "HS384", "HS512"}),
		jwt.WithExpirationRequired(),
		jwt.WithTimeFunc(a.now),
		jwt.WithLeeway(30 * time.Second),
	}
	if a.config.JWTIssuer != "" {
		opts = append(opts, jwt.WithIssuer(a.config.JWTIssuer))
	}
	if a.config.JWTAudience != "" {
		opts = append(opts, jwt.WithAudience(a.config.JWTAudience))
	}

	claims := jwt.MapClaims{}
	if _, err := jwt.ParseWithClaims(token, claims, func(*jwt.Token) (interface{}, error) {
		return []byte(a.config.JWTSecret), nil
	}, opts...); err != nil {
		return nil, err
	}

	sub, err := claims.GetSubject()
	if err != nil || sub == "" {
		return nil, errors.New("token has no subject")
	}
	email, _ := claims["email"].(string)
	isAdmin, _ := claims["admin"].(bool)

	return &auth.Principal{
		Method:  auth.MethodJWT,
		UserID:  sub,
		Email:   email,
		IsAdmin: isAdmin,
		Claims:  map[string]interface{}(claims),
	}, nil
}

// AuthInterceptor provides API key, admin key and JWT authentication.
func AuthInterceptor(config *AuthConfig) grpc.UnaryServerInterceptor {
	a := NewAuthenticator(config)
	return func(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
		ctx, err := a.Authenticate(ctx, info.FullMethod)
		if err != nil {
			return nil, err
		}
		return handler(ctx, req)
	}
}

// StreamAuthInterceptor provides authentication for streaming RPCs.
func StreamAuthInterceptor(config *AuthConfig) grpc.StreamServerInterceptor {
	a := NewAuthenticator(config)
	return func(srv interface{}, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		ctx, err := a.Authenticate(ss.Context(), info.FullMethod)
		if err != nil {
			return err
		}
		return handler(srv, &contextStream{ServerStream: ss, ctx: ctx})
	}
}

// contextStream overrides the context of a server stream.
type contextStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *contextStream) Context() context.Context { return s.ctx }

// validateAPIKey checks if the provided key matches any valid key.
func validateAPIKey(key string, validKeys []string) bool {
	for _, validKey := range validKeys {
		if subtle.ConstantTimeCompare([]byte(key), []byte(validKey)) == 1 {
			return true
		}
	}
	return false
}
