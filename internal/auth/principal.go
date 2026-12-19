// Package auth carries the verified caller identity through a request context.
//
// The identity is attached by the authentication interceptor only after a
// credential (API key, admin key/secret, or signed JWT) has been verified on
// the server. Nothing downstream should derive identity from raw client
// metadata; use FromContext instead.
package auth

import "context"

// Method identifies how a principal was authenticated.
type Method string

const (
	// MethodAPIKey is a shared service credential. It carries no user identity.
	MethodAPIKey Method = "api_key"
	// MethodJWT is a signed bearer token whose claims were verified.
	MethodJWT Method = "jwt"
	// MethodAdminKey is the server-configured admin key/secret pair.
	MethodAdminKey Method = "admin_key"
	// MethodOAuth is an access token from an external OAuth authorization
	// server, verified against its published keys. It never grants admin.
	MethodOAuth Method = "oauth"
)

// Principal is the verified identity of a caller.
type Principal struct {
	Method  Method
	UserID  string
	Email   string
	IsAdmin bool
	// Issuer is the OAuth authorization server that issued the token, for
	// MethodOAuth principals.
	Issuer string
	// Scopes are the OAuth scopes granted to the token, if any.
	Scopes []string
	Claims map[string]interface{}
}

type principalKey struct{}

// WithPrincipal returns a copy of ctx carrying p.
func WithPrincipal(ctx context.Context, p *Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

// FromContext returns the verified principal, or nil for anonymous callers.
func FromContext(ctx context.Context) *Principal {
	p, _ := ctx.Value(principalKey{}).(*Principal)
	return p
}
