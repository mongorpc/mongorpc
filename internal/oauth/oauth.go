// Package oauth lets MongoRPC act as an OAuth 2.1 resource server for an
// external authorization server, as the MCP authorization specification
// requires of MCP servers.
//
// It verifies JWT access tokens signed with the authorization server's
// published keys (JWKS), checks that they were issued by that server for
// this resource (RFC 8707 audience binding) and carry the required scopes,
// and serves OAuth 2.0 Protected Resource Metadata (RFC 9728) so MCP
// clients can discover the authorization server on their own.
package oauth

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	mcpauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"

	"github.com/mongorpc/mongorpc/internal/auth"
)

// safePathChars are the characters allowed in the resource URL's path.
const safePathChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-._~/"

// MetadataPrefix is the well-known path of protected resource metadata.
const MetadataPrefix = "/.well-known/oauth-protected-resource"

// signingAlgs are the asymmetric JWS algorithms accepted for access tokens.
// Symmetric (HS*) and "none" are never accepted from an external issuer.
var signingAlgs = []string{
	"RS256", "RS384", "RS512",
	"PS256", "PS384", "PS512",
	"ES256", "ES384", "ES512",
	"EdDSA",
}

var (
	// ErrInvalidToken means the token is malformed, expired, badly signed,
	// or not issued by the configured issuer for this resource.
	ErrInvalidToken = errors.New("invalid token")
	// ErrUnavailable means the authorization server's signing keys could
	// not be fetched, so the token could not be checked. Callers should
	// retry rather than discard the token.
	ErrUnavailable = errors.New("signing keys unavailable")
	// ErrInsufficientScope means the token is valid but lacks a required
	// scope.
	ErrInsufficientScope = errors.New("insufficient scope")
)

// Config configures access token verification.
type Config struct {
	// Issuer is the authorization server's issuer identifier. Tokens must
	// carry it as "iss", and it is advertised in the resource metadata.
	Issuer string
	// Resource is this server's canonical resource URI, normally the MCP
	// endpoint URL such as https://db.example.com/mcp. MCP clients request
	// tokens for it with the RFC 8707 resource parameter.
	Resource string
	// Audience is the "aud" value tokens must carry. It defaults to
	// Resource; set it only for authorization servers that cannot put the
	// resource URI in "aud".
	Audience string
	// JWKSURL is the authorization server's key set. When empty it is read
	// from the issuer's OAuth or OpenID Connect discovery metadata.
	JWKSURL string
	// Scopes must all be granted to the token. They are advertised as
	// scopes_supported and in WWW-Authenticate challenges.
	Scopes []string
	// ResourceName is shown to users by some clients. Defaults to MongoRPC.
	ResourceName string
	// ResourceDocumentation is an optional URL of developer documentation.
	ResourceDocumentation string
	// HTTPClient fetches discovery metadata and keys. Defaults to a client
	// with a 10 second timeout.
	HTTPClient *http.Client
	// KeyRefresh is how long fetched keys are trusted before refetching.
	// Defaults to one hour.
	KeyRefresh time.Duration
}

// Verifier verifies access tokens from the configured authorization server.
type Verifier struct {
	cfg      Config
	audience string
	// resourceURL is cfg.Resource, parsed.
	resourceURL *url.URL
	keys        *keySet
	now         func() time.Time

	jwksMu  sync.Mutex
	jwksURL string
}

// New validates cfg and returns a Verifier. Keys are fetched on first use,
// so the authorization server need not be reachable at startup.
func New(cfg Config) (*Verifier, error) {
	if cfg.Issuer == "" {
		return nil, errors.New("oauth: issuer is required")
	}
	if err := checkURL("issuer", cfg.Issuer, false); err != nil {
		return nil, err
	}
	if cfg.Resource == "" {
		return nil, errors.New("oauth: resource URL is required (the public URL of the MCP endpoint)")
	}
	if err := checkURL("resource", cfg.Resource, false); err != nil {
		return nil, err
	}
	if cfg.JWKSURL != "" {
		if err := checkURL("JWKS URL", cfg.JWKSURL, true); err != nil {
			return nil, err
		}
	}
	for _, s := range cfg.Scopes {
		if s == "" || strings.ContainsAny(s, " \"\\") {
			return nil, fmt.Errorf("oauth: invalid scope %q", s)
		}
	}
	if cfg.ResourceName == "" {
		cfg.ResourceName = "MongoRPC"
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 10 * time.Second}
	}
	// Keys and metadata must come over https, redirects included.
	client := *cfg.HTTPClient
	next := client.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := checkURL("redirect", req.URL.String(), true); err != nil {
			return err
		}
		if next != nil {
			return next(req, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	cfg.HTTPClient = &client
	if cfg.KeyRefresh <= 0 {
		cfg.KeyRefresh = time.Hour
	}
	resourceURL, err := url.Parse(cfg.Resource)
	if err != nil {
		return nil, fmt.Errorf("oauth: resource: %w", err)
	}
	// The metadata is served at a path derived from the resource path, so
	// keep that path to characters that are literal in a ServeMux pattern.
	if strings.Trim(resourceURL.Path, safePathChars) != "" || strings.Contains(resourceURL.Path, "//") {
		return nil, fmt.Errorf("oauth: resource %q: path may only use letters, digits and - . _ ~ /", cfg.Resource)
	}
	v := &Verifier{cfg: cfg, audience: cfg.Audience, resourceURL: resourceURL, now: time.Now, jwksURL: cfg.JWKSURL}
	if v.audience == "" {
		v.audience = cfg.Resource
	}
	v.keys = &keySet{
		url:             v.keySetURL,
		client:          cfg.HTTPClient,
		refreshInterval: cfg.KeyRefresh,
		minRefetch:      time.Minute,
		now:             func() time.Time { return v.now() },
	}
	return v, nil
}

// checkURL requires an absolute https URL without a fragment, and without
// a query unless allowQuery is set (some providers' JWKS URLs carry one).
// Plain http is allowed for loopback hosts, for local development.
func checkURL(name, raw string, allowQuery bool) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("oauth: %s: %w", name, err)
	}
	if u.Host == "" || u.Fragment != "" || (u.RawQuery != "" && !allowQuery) {
		return fmt.Errorf("oauth: %s %q must be an absolute URL without query or fragment", name, raw)
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		host := u.Hostname()
		if host == "localhost" {
			return nil
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return nil
		}
	}
	return fmt.Errorf("oauth: %s %q must use https", name, raw)
}

// keySetURL returns the configured JWKS URL, or discovers it from the
// issuer's metadata the first time it is needed.
func (v *Verifier) keySetURL(ctx context.Context) (string, error) {
	v.jwksMu.Lock()
	defer v.jwksMu.Unlock()
	if v.jwksURL != "" {
		return v.jwksURL, nil
	}
	meta, err := mcpauth.GetAuthServerMetadata(ctx, v.cfg.Issuer, v.cfg.HTTPClient)
	if err != nil {
		return "", fmt.Errorf("discover authorization server metadata: %w", err)
	}
	if meta == nil || meta.JWKSURI == "" {
		return "", fmt.Errorf("authorization server %s publishes no jwks_uri; set the JWKS URL", v.cfg.Issuer)
	}
	if err := checkURL("jwks_uri", meta.JWKSURI, true); err != nil {
		return "", err
	}
	v.jwksURL = meta.JWKSURI
	return v.jwksURL, nil
}

// Scopes returns the scopes every token must carry.
func (v *Verifier) Scopes() []string { return slices.Clone(v.cfg.Scopes) }

// Resource returns the canonical resource URI.
func (v *Verifier) Resource() string { return v.cfg.Resource }

// Verify checks an access token and returns the principal it identifies.
// It returns an error wrapping ErrInvalidToken or ErrInsufficientScope.
//
// Tokens never grant admin rights: what an OAuth caller may do is decided
// by the security rules, which see the token's subject, scopes and claims.
func (v *Verifier) Verify(ctx context.Context, token string) (*auth.Principal, error) {
	claims := jwt.MapClaims{}
	_, err := jwt.ParseWithClaims(token, claims, func(t *jwt.Token) (interface{}, error) {
		kid, _ := t.Header["kid"].(string)
		return v.keys.key(ctx, kid)
	},
		jwt.WithValidMethods(signingAlgs),
		jwt.WithIssuer(v.cfg.Issuer),
		jwt.WithExpirationRequired(),
		jwt.WithIssuedAt(),
		jwt.WithLeeway(30*time.Second),
		jwt.WithTimeFunc(v.now),
	)
	if errors.Is(err, errNoKeys) {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidToken, err)
	}

	// RFC 8707: the token must have been issued for this resource.
	aud, err := claims.GetAudience()
	if err != nil || !oauthex.MatchesResource(aud, v.audience) {
		return nil, fmt.Errorf("%w: audience %v is not %q", ErrInvalidToken, []string(aud), v.audience)
	}
	sub, err := claims.GetSubject()
	if err != nil || sub == "" {
		return nil, fmt.Errorf("%w: token has no subject", ErrInvalidToken)
	}

	scopes := tokenScopes(claims)
	for _, want := range v.cfg.Scopes {
		if !slices.Contains(scopes, want) {
			return nil, fmt.Errorf("%w: missing %q", ErrInsufficientScope, want)
		}
	}

	email, _ := claims["email"].(string)
	return &auth.Principal{
		Method: auth.MethodOAuth,
		Issuer: v.cfg.Issuer,
		UserID: sub,
		Email:  email,
		Scopes: scopes,
		Claims: map[string]interface{}(claims),
	}, nil
}

// tokenScopes reads the granted scopes from the "scope" claim (RFC 9068, a
// space-separated string) or, as some providers issue, "scp" (a string or
// an array).
func tokenScopes(claims jwt.MapClaims) []string {
	var out []string
	for _, name := range []string{"scope", "scp"} {
		switch v := claims[name].(type) {
		case string:
			out = append(out, strings.Fields(v)...)
		case []interface{}:
			for _, s := range v {
				if s, ok := s.(string); ok && s != "" {
					out = append(out, s)
				}
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// MetadataURL is the absolute URL of the resource's protected resource
// metadata, as given in WWW-Authenticate challenges.
func (v *Verifier) MetadataURL() string {
	u := *v.resourceURL
	u.Path = v.MetadataPath()
	u.RawPath = ""
	return u.String()
}

// MetadataPath is where the metadata is served: the well-known prefix
// followed by the resource URI's path (RFC 9728 section 3.1).
func (v *Verifier) MetadataPath() string {
	return MetadataPrefix + strings.TrimSuffix(v.resourceURL.Path, "/")
}

// Metadata returns the protected resource metadata document.
func (v *Verifier) Metadata() *oauthex.ProtectedResourceMetadata {
	return &oauthex.ProtectedResourceMetadata{
		Resource:               v.cfg.Resource,
		AuthorizationServers:   []string{v.cfg.Issuer},
		ScopesSupported:        v.Scopes(),
		BearerMethodsSupported: []string{"header"},
		ResourceName:           v.cfg.ResourceName,
		ResourceDocumentation:  v.cfg.ResourceDocumentation,
	}
}

// MetadataHandler serves the protected resource metadata document.
func (v *Verifier) MetadataHandler() http.Handler {
	return mcpauth.ProtectedResourceMetadataHandler(v.Metadata())
}

// Challenge returns a WWW-Authenticate value for a failed request (RFC
// 6750 section 3, RFC 9728 section 5.1). errCode is "", "invalid_token" or
// "insufficient_scope".
func (v *Verifier) Challenge(errCode string) string {
	var params []string
	if errCode != "" {
		params = append(params, fmt.Sprintf("error=%q", errCode))
	}
	params = append(params, fmt.Sprintf("resource_metadata=%q", v.MetadataURL()))
	if len(v.cfg.Scopes) > 0 {
		params = append(params, fmt.Sprintf("scope=%q", strings.Join(v.cfg.Scopes, " ")))
	}
	return "Bearer " + strings.Join(params, ", ")
}
