# MCP server for AI agents

MongoRPC can serve a [Model Context Protocol](https://modelcontextprotocol.io) endpoint so AI agents and assistants (Claude, ChatGPT, Cursor, VS Code, and anything else that speaks MCP) can query your MongoDB through the same authentication and security rules as your apps.

```bash
mongorpc --mcp --jwt-secret "$JWT_SECRET" --rules rules.yaml
```

The endpoint is `http://<address>/mcp` on the same port as the gRPC, gRPC-Web and Connect API. It uses the **stateless Streamable HTTP** transport: every request is independent, there is no `Mcp-Session-Id`, and the server can run behind any load balancer without sticky sessions. `GET` and `DELETE` return 405.

## Security model

Every tool call is executed as a MongoRPC RPC over an in-process channel that runs the full interceptor chain. Nothing in the MCP layer talks to MongoDB directly, so:

- **Authentication** is the same as for the API. Send `Authorization: Bearer <JWT>` (signed with `--jwt-secret`, or an [OAuth access token](#oauth)), `X-Api-Key`, or the admin key and secret. Requests without valid credentials are refused with `401` and a `WWW-Authenticate: Bearer` challenge before any MCP message is read (unless the server allows anonymous access because no API keys, JWT secret or OAuth issuer are configured).
- **Security rules** are evaluated for every call with the caller's verified identity. An agent holding Alice's token can read and write exactly what Alice's rules allow. A denied call returns a tool error starting with `PermissionDenied`.
- **Rate limiting, logging, validation and the circuit breaker** apply to tool calls as they do to SDK calls.
- **Server-side JavaScript is refused.** `$where`, `$function` and `$accumulator` are rejected anywhere in a filter, update or pipeline, whatever the rules say, so a prompt-injected agent cannot run code in MongoDB.
- **Writes are off by default.** Only the read tools are listed unless you start the server with `--mcp-allow-writes`. Rules still decide whether each write is allowed.

Give agents a short-lived JWT for the user they act for rather than an admin key. Verified admins (`admin: true` claim or the admin key) bypass rules.

## Tools

| Tool | Rule checked | Description |
|------|--------------|-------------|
| `find` | `read` | Documents matching a filter, with optional `sort`, `skip` and `limit`. |
| `count` | `read` | Number of documents matching a filter. |
| `aggregate` | `read`, plus `admin` for untyped stages | Runs an aggregation pipeline. |
| `list_collections` | `admin` | Collection names in a database. |
| `insert_documents` | `create` (per document) | Inserts documents. Needs `--mcp-allow-writes`. |
| `update_documents` | `update` | Applies `$set`, `$unset` and `$inc` to every match. Needs `--mcp-allow-writes`. |
| `delete_documents` | `delete` | Deletes every match. Needs `--mcp-allow-writes`. |

Every tool takes an optional `database` (defaulting to `--database`) and a `collection`. Filters, sorts and stages use MongoDB query syntax as JSON. Write ObjectIds as `{"$oid": "<24 hex chars>"}`. Results come back as structured content and use MongoDB Extended JSON (relaxed) for types JSON cannot express, such as `{"$oid": ...}`, `{"$date": ...}` and `{"$numberDecimal": ...}`.

`find` and `aggregate` return at most `--mcp-max-results` documents (default 100, at most 1000) and set `truncated: true` when there were more.

In `aggregate`, the stages `$match`, `$sort`, `$limit`, `$skip`, `$count` and `$sample` are checked against the collection's `read` rule. Any other stage (`$group`, `$project`, `$lookup` and so on) is passed through as a raw stage, which the rules treat as an `admin` operation because its effects cannot be scoped to one collection.

`update_documents` and `delete_documents` require an explicit `filter`; pass `{}` to match every document.

## Configuration

| Flag | Environment | Default | Description |
|------|-------------|---------|-------------|
| `--mcp` | `MONGORPC_MCP` | `false` | Serve the MCP endpoint at `/mcp` |
| `--mcp-allow-writes` | `MONGORPC_MCP_ALLOW_WRITES` | `false` | List the insert, update and delete tools |
| `--mcp-max-results` | `MONGORPC_MCP_MAX_RESULTS` | `100` | Most documents a `find` or `aggregate` call returns (max 1000) |

When `--cors-origins` is set, browser-based MCP clients from those origins can call `/mcp` too.

## OAuth

Most MCP clients (Claude, ChatGPT, Cursor, VS Code and others) can sign the user in by themselves, following the [MCP authorization specification](https://modelcontextprotocol.io/specification/2026-07-28/basic/authorization). MongoRPC supports this as an OAuth 2.1 **resource server**: you bring the authorization server (Auth0, Okta, Microsoft Entra ID, Keycloak, Clerk, WorkOS, Stytch, Descope, Ory, ...), and MongoRPC tells clients where it is and verifies the tokens it issues.

```bash
mongorpc --mcp --rules rules.yaml \
  --oauth-issuer https://auth.example.com/ \
  --oauth-resource https://db.example.com/mcp \
  --oauth-scopes mongorpc
```

What happens when a client connects to `https://db.example.com/mcp` without a token:

1. MongoRPC answers `401` with
   `WWW-Authenticate: Bearer resource_metadata="https://db.example.com/.well-known/oauth-protected-resource/mcp", scope="mongorpc"`.
2. The client fetches that [Protected Resource Metadata](https://datatracker.ietf.org/doc/html/rfc9728) document, which names `--oauth-issuer` as its authorization server, plus `scopes_supported`.
3. The client discovers the authorization server's endpoints, registers itself (Client ID Metadata Document, pre-registration or dynamic registration, depending on your provider), and signs the user in with PKCE, asking for a token for `resource=https://db.example.com/mcp`.
4. The client calls `/mcp` with that access token. MongoRPC verifies it and runs every tool call as that user, under your rules.

The metadata is served at `/.well-known/oauth-protected-resource` followed by the path of `--oauth-resource` (and also at `/.well-known/oauth-protected-resource` itself). If MongoRPC runs behind a proxy, route `/.well-known/oauth-protected-resource*` to it as well as `/mcp`.

### Token checks

An access token is accepted when it:

- is a JWT signed with RS256/384/512, PS256/384/512, ES256/384/512 or EdDSA by a key in the issuer's JWKS. The JWKS URL comes from the issuer's OAuth (RFC 8414) or OpenID Connect discovery document, or from `--oauth-jwks-url`. Keys are cached for an hour and refetched when a token names an unknown key ID (at most once a minute), so key rotation needs no restart. If refreshing keeps failing, cached keys are trusted for at most 24 hours more, and a key set that no longer lists a key retires it at once;
- has `iss` equal to `--oauth-issuer` and an unexpired `exp`;
- has an `aud` equal to `--oauth-resource` (a trailing `/` is ignored), so a token issued for another service cannot be replayed here ([RFC 8707](https://www.rfc-editor.org/rfc/rfc8707.html)). If your provider cannot put the resource URL in `aud`, set the value it uses with `--oauth-audience`;
- has a `sub`, and carries every scope in `--oauth-scopes` (read from `scope` or `scp`).

A bad, expired or foreign token gets `401` with `error="invalid_token"`. If the issuer's keys cannot be fetched at all, the token cannot be checked, so the answer is `503` on `/mcp` (with `Retry-After`) and `Unavailable` on the API, and clients retry instead of signing in again. A valid token missing a required scope gets `403` with `error="insufficient_scope"` and the scopes to ask for, so the client can step up.

Tokens signed with `--jwt-secret` (HS256/384/512), API keys and the admin key keep working beside OAuth. OAuth tokens are accepted on the whole API, not only `/mcp`, so an app that signs users in with the same provider can call MongoRPC directly with the same kind of token.

### Rules for OAuth callers

OAuth tokens map onto the same rule variables as other JWTs: `auth.userId` is `sub`, `auth.email` is `email`, and `auth.claims` holds every claim. Their scopes are in `auth.scopes`. An OAuth token **never** makes the caller an admin, whatever its claims say, so agents signed in through OAuth are always held to the rules.

`auth.userId` is the token's `sub` whichever way the caller signed in. If you also accept tokens signed with `--jwt-secret` and the two do not share user IDs, the same `sub` could name two different people: add `auth.method == "oauth"` (or `"jwt"`) to the rules that compare owners. Idempotency keys are always kept apart per issuer.

```yaml
rules:
  - path: app/todos
    operation: read
    allow: '"todos:read" in auth.scopes && existing.owner == auth.userId'
  - path: app/todos
    operation: create
    allow: '"todos:write" in auth.scopes && incoming.owner == auth.userId'
```

### Configuration

| Flag | Environment | Description |
|------|-------------|-------------|
| `--oauth-issuer` | `MONGORPC_OAUTH_ISSUER` | Issuer identifier of the authorization server, exactly as it appears in `iss` and its metadata |
| `--oauth-resource` | `MONGORPC_OAUTH_RESOURCE` | Public URL of the MCP endpoint, such as `https://db.example.com/mcp`. Required with `--oauth-issuer` |
| `--oauth-scopes` | `MONGORPC_OAUTH_SCOPES` | Scopes every token must carry, advertised to clients. Optional |
| `--oauth-audience` | `MONGORPC_OAUTH_AUDIENCE` | `aud` value to require instead of the resource URL. Optional |
| `--oauth-jwks-url` | `MONGORPC_OAUTH_JWKS_URL` | Key set URL, when the issuer publishes no discovery metadata. Optional |

URLs must use `https`, except for `localhost` and loopback addresses during development.

In your provider, create an API (resource server) whose identifier is the `--oauth-resource` URL, allow the clients you want (enable dynamic client registration or Client ID Metadata Documents if you want any MCP client to connect), and define the scopes you list in `--oauth-scopes`.

## Connecting a client

With OAuth configured, add the server by URL only and the client will open a browser to sign you in:

```bash
claude mcp add --transport http mongorpc https://db.example.com/mcp
```

Without OAuth, give the client a token yourself:

Claude Code:

```bash
claude mcp add --transport http mongorpc http://localhost:50051/mcp \
  --header "Authorization: Bearer $TOKEN"
```

Any client configured with a JSON file (Cursor, VS Code, Claude Desktop through a remote connector) uses the same URL and header:

```json
{
  "mcpServers": {
    "mongorpc": {
      "type": "http",
      "url": "https://db.example.com/mcp",
      "headers": { "Authorization": "Bearer ${MONGORPC_TOKEN}" }
    }
  }
}
```

Try it with curl:

```bash
curl -s http://localhost:50051/mcp \
  -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  -H "Authorization: Bearer $TOKEN" \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"find","arguments":{"collection":"todos","filter":{"done":false},"limit":5}}}'
```

## Example rules

Let support agents read tickets and add notes, and nothing else:

```yaml
rules:
  - path: app/tickets
    operation: read
    allow: auth.claims.role == "support"
  - path: app/notes
    operation: create
    allow: auth.claims.role == "support" && incoming.author == auth.userId
```

When a rules file is loaded, operations without a rule are denied. Without `--rules` the server allows every read and write (but not admin operations), so always pass a rules file when exposing `/mcp` beyond your own machine. Because the agent uses the caller's own token, the same rules protect data whether the request comes from your app, an SDK or an agent.

## Not yet supported

- Token introspection (RFC 7662) for opaque access tokens. Access tokens must be JWTs.
- Per-tool scopes. Scope checks apply to the whole endpoint; use `auth.scopes` in rules for finer control.
- Projections in `find` (use `aggregate` with admin rights, or filter fields client-side).
- Change streams and transactions as tools.
