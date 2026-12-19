package mcpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"github.com/golang-jwt/jwt/v5"
	"google.golang.org/grpc"

	mongorpcv1 "github.com/mongorpc/mongorpc/gen/mongorpc/v1"
	"github.com/mongorpc/mongorpc/internal/middleware"
	"github.com/mongorpc/mongorpc/internal/oauth"
	"github.com/mongorpc/mongorpc/internal/oauth/oauthtest"
	"github.com/mongorpc/mongorpc/internal/rules"
	"github.com/mongorpc/mongorpc/internal/transport"
)

type oauthEnv struct {
	env
	as  *oauthtest.Server
	key *oauthtest.Key
}

// newOAuthEnv serves /mcp and its protected resource metadata, accepting
// access tokens from a fake authorization server that must carry the
// "mongorpc" scope.
func newOAuthEnv(t *testing.T, ruleConfigs ...rules.RuleConfig) *oauthEnv {
	t.Helper()
	key := oauthtest.NewECKey(t, "k1")
	as := oauthtest.New(t, key)

	var handler http.Handler
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handler.ServeHTTP(w, r) }))
	t.Cleanup(ts.Close)

	verifier, err := oauth.New(oauth.Config{Issuer: as.URL, Resource: ts.URL + Path, Scopes: []string{"mongorpc"}})
	if err != nil {
		t.Fatal(err)
	}
	engine, err := rules.NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.LoadConfig(&rules.Config{Rules: ruleConfigs}); err != nil {
		t.Fatal(err)
	}
	authConfig := &middleware.AuthConfig{JWTSecret: testSecret, OAuth: verifier}
	local := transport.NewLocalChannel()
	registrar := transport.NewRegistrar(local,
		[]grpc.UnaryServerInterceptor{middleware.AuthInterceptor(authConfig), rules.RulesInterceptor(engine)},
		[]grpc.StreamServerInterceptor{middleware.StreamAuthInterceptor(authConfig), rules.StreamRulesInterceptor(engine)},
	)
	db := &fakeDB{docs: []*mongorpcv1.Document{
		{Id: &mongorpcv1.ObjectId{Hex: "65a000000000000000000001"}, Fields: map[string]*mongorpcv1.Value{"name": strVal("one")}},
	}}
	mongorpcv1.RegisterMongoRPCServer(registrar, db)

	srv := New(Config{
		Conn:            local,
		Auth:            middleware.NewAuthenticator(authConfig),
		OAuth:           verifier,
		DefaultDatabase: "app",
		Version:         "test",
	})
	handler = transport.NewHandler(connect.NewServer(), nil,
		transport.Route{Pattern: Path, Handler: srv.Handler()},
		transport.Route{Pattern: verifier.MetadataPath(), Handler: verifier.MetadataHandler()},
	)
	return &oauthEnv{env: env{db: db, url: ts.URL + Path}, as: as, key: key}
}

func (e *oauthEnv) token(t *testing.T, sub, scope string) string {
	return e.as.Token(t, e.key, jwt.MapClaims{"sub": sub, "aud": e.url, "scope": scope})
}

func post(t *testing.T, url, authorization string) *http.Response {
	t.Helper()
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp
}

// challengeParam extracts a quoted auth-param from a WWW-Authenticate value.
func challengeParam(h, name string) (string, bool) {
	_, rest, ok := strings.Cut(h, name+`="`)
	if !ok {
		return "", false
	}
	v, _, _ := strings.Cut(rest, `"`)
	return v, true
}

func getJSON(t *testing.T, url string, into any) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: %s", url, resp.Status)
	}
	if err := json.NewDecoder(resp.Body).Decode(into); err != nil {
		t.Fatal(err)
	}
}

// TestOAuthDiscovery walks the MCP authorization discovery flow: a 401
// challenge points at the protected resource metadata, which names the
// authorization server, whose metadata names the keys.
func TestOAuthDiscovery(t *testing.T) {
	e := newOAuthEnv(t, aliceReads)

	resp := post(t, e.url, "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status %d, want 401", resp.StatusCode)
	}
	ch := resp.Header.Get("WWW-Authenticate")
	if !strings.HasPrefix(ch, "Bearer ") {
		t.Fatalf("challenge %q", ch)
	}
	if _, ok := challengeParam(ch, "error"); ok {
		t.Errorf("challenge to a request without credentials has an error code: %q", ch)
	}
	if scope, _ := challengeParam(ch, "scope"); scope != "mongorpc" {
		t.Errorf("scope = %q, want mongorpc", scope)
	}
	metaURL, ok := challengeParam(ch, "resource_metadata")
	if !ok {
		t.Fatalf("challenge %q has no resource_metadata", ch)
	}
	if !strings.HasSuffix(metaURL, "/.well-known/oauth-protected-resource/mcp") {
		t.Errorf("resource_metadata = %q", metaURL)
	}

	var prm struct {
		Resource             string   `json:"resource"`
		AuthorizationServers []string `json:"authorization_servers"`
		ScopesSupported      []string `json:"scopes_supported"`
		BearerMethods        []string `json:"bearer_methods_supported"`
	}
	getJSON(t, metaURL, &prm)
	if prm.Resource != e.url {
		t.Errorf("resource = %q, want %q", prm.Resource, e.url)
	}
	if len(prm.AuthorizationServers) != 1 || prm.AuthorizationServers[0] != e.as.URL {
		t.Fatalf("authorization_servers = %v", prm.AuthorizationServers)
	}
	if len(prm.ScopesSupported) != 1 || prm.ScopesSupported[0] != "mongorpc" {
		t.Errorf("scopes_supported = %v", prm.ScopesSupported)
	}

	var asm struct {
		Issuer  string `json:"issuer"`
		JWKSURI string `json:"jwks_uri"`
	}
	getJSON(t, prm.AuthorizationServers[0]+"/.well-known/oauth-authorization-server", &asm)
	if asm.Issuer != e.as.URL || asm.JWKSURI == "" {
		t.Errorf("authorization server metadata %+v", asm)
	}
}

func TestOAuthChallenges(t *testing.T) {
	e := newOAuthEnv(t, aliceReads)

	resp := post(t, e.url, "Bearer not-a-token")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("bad token: status %d, want 401", resp.StatusCode)
	}
	if code, _ := challengeParam(resp.Header.Get("WWW-Authenticate"), "error"); code != "invalid_token" {
		t.Errorf("bad token: error = %q, want invalid_token", code)
	}

	// A token for another resource is refused (RFC 8707 audience binding).
	other := e.as.Token(t, e.key, jwt.MapClaims{"sub": "alice", "aud": "https://other.example.com/mcp", "scope": "mongorpc"})
	if resp := post(t, e.url, "Bearer "+other); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("other audience: status %d, want 401", resp.StatusCode)
	}

	resp = post(t, e.url, "Bearer "+e.token(t, "alice", "openid"))
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("missing scope: status %d, want 403", resp.StatusCode)
	}
	ch := resp.Header.Get("WWW-Authenticate")
	if code, _ := challengeParam(ch, "error"); code != "insufficient_scope" {
		t.Errorf("missing scope: error = %q in %q", code, ch)
	}
	if scope, _ := challengeParam(ch, "scope"); scope != "mongorpc" {
		t.Errorf("missing scope: scope = %q", scope)
	}
	if _, ok := challengeParam(ch, "resource_metadata"); !ok {
		t.Errorf("missing scope: no resource_metadata in %q", ch)
	}
}

// TestOAuthTokenUsesRules checks that an OAuth caller is held to the
// security rules under the token's subject and scopes.
func TestOAuthTokenUsesRules(t *testing.T) {
	e := newOAuthEnv(t, rules.RuleConfig{
		Path: "app/items", Operation: "read",
		Allow: `auth.userId == "alice" && "items:read" in auth.scopes`,
	})

	s := dial(t, &e.env, e.token(t, "alice", "mongorpc items:read"))
	var out struct {
		Documents []map[string]any `json:"documents"`
	}
	structured(t, call(t, s, "find", map[string]any{"collection": "items"}), &out)
	if len(out.Documents) != 1 {
		t.Fatalf("got %d documents, want 1", len(out.Documents))
	}

	// Same user without the scope the rule asks for.
	s = dial(t, &e.env, e.token(t, "alice", "mongorpc"))
	wantDenied(t, call(t, s, "find", map[string]any{"collection": "items"}))

	// Another user with the scope.
	s = dial(t, &e.env, e.token(t, "bob", "mongorpc items:read"))
	wantDenied(t, call(t, s, "find", map[string]any{"collection": "items"}))

	// Existing HS256 tokens keep working beside OAuth.
	s = dial(t, &e.env, token(t, "alice", false))
	wantDenied(t, call(t, s, "find", map[string]any{"collection": "items"}))
}
