# MCP server for AI agents

MongoRPC can serve a [Model Context Protocol](https://modelcontextprotocol.io) endpoint so AI agents and assistants (Claude, ChatGPT, Cursor, VS Code, and anything else that speaks MCP) can query your MongoDB through the same authentication and security rules as your apps.

```bash
mongorpc --mcp --jwt-secret "$JWT_SECRET" --rules rules.yaml
```

The endpoint is `http://<address>/mcp` on the same port as the gRPC, gRPC-Web and Connect API. It uses the **stateless Streamable HTTP** transport: every request is independent, there is no `Mcp-Session-Id`, and the server can run behind any load balancer without sticky sessions. `GET` and `DELETE` return 405.

## Security model

Every tool call is executed as a MongoRPC RPC over an in-process channel that runs the full interceptor chain. Nothing in the MCP layer talks to MongoDB directly, so:

- **Authentication** is the same as for the API. Send `Authorization: Bearer <JWT>`, `X-Api-Key`, or the admin key and secret. Requests without valid credentials are refused with `401` and a `WWW-Authenticate: Bearer` challenge before any MCP message is read (unless the server allows anonymous access because no API keys or JWT secret are configured).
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

## Connecting a client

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

- OAuth 2.1 authorization discovery (protected resource metadata). Clients must be given a token, as above.
- Projections in `find` (use `aggregate` with admin rights, or filter fields client-side).
- Change streams and transactions as tools.
