# Changelog

All notable changes to this project will be documented in this file.

## [Unreleased]

### Security
- **Update and delete rules can check the stored document.** An `update` or `delete` rule that uses `existing` is now evaluated against every document `UpdateDocument`, `DeleteDocument`, `UpdateMany` and `DeleteMany` (and the MCP write tools) would change, so `existing.owner == auth.userId` makes writes owner-only. Previously these rules never saw the stored document: a rule that read `existing` failed every write with `Internal`, so owner-only writes could not be expressed, and the usual fallback `auth.userId != ''` let any signed-in user change or delete anyone's documents. Each document is written only while it is unchanged since its check, so a concurrent change cannot slip between check and write. See [docs/rules.md](docs/rules.md#update-and-delete-rules-are-checked-per-document).
- Field and composite filters were ignored and matched every document, so `UpdateMany` or `DeleteMany` with one changed the whole collection. They now return `InvalidArgument` until they are supported; the SDKs send raw filters and are not affected.
- `UpdateDocument` with `return_document` no longer returns a document the caller's read rule denies.

### Added
- **OAuth for MCP clients.** With `--mcp`, `--oauth-issuer` and `--oauth-resource`, MongoRPC acts as an OAuth 2.1 resource server as the MCP authorization specification (2026-07-28) requires: it serves Protected Resource Metadata (RFC 9728) at `/.well-known/oauth-protected-resource` followed by the resource URL's path (`/.well-known/oauth-protected-resource/mcp` for `https://db.example.com/mcp`), answers unauthenticated `/mcp` requests with `401` and a `WWW-Authenticate` challenge carrying `resource_metadata` and `scope`, and answers tokens missing a required scope (`--oauth-scopes`) with `403 insufficient_scope`. Clients such as Claude, ChatGPT, Cursor and VS Code can then sign users in through your identity provider without a pasted token. See [docs/mcp.md](docs/mcp.md#oauth).
- Access tokens from the external issuer are verified against its JWKS (RS*, PS*, ES*, EdDSA; discovered from the issuer's metadata or set with `--oauth-jwks-url`), must name this server as audience (RFC 8707, or `--oauth-audience`), and are accepted by the whole API, not only `/mcp`. Keys are cached and refetched on rotation. Tokens map to `auth.userId`, `auth.email` and `auth.claims` as before, never grant admin, and their scopes are available to rules as the new `auth.scopes` list, next to the new `auth.method` (`jwt`, `oauth`, `api_key`, `admin_key`). If the issuer's keys cannot be fetched, OAuth callers get `Unavailable` (503 on `/mcp`) rather than an authentication error.

### Fixed
- **Live queries see deletes under owner rules.** `Watch` checked delete events against a document holding only `_id`, so a read rule that reads a field, such as `existing.owner == auth.userId`, dropped every delete and live queries kept deleted documents. Deletes are now checked against the deleted document: rule-checked streams ask MongoDB for pre-images, and the first such `Watch` of a collection turns on `changeStreamPreAndPostImages` for it (`--watch-pre-images`, default on, MongoDB 6.0+). Without a pre-image, a delete is still sent when the stream already sent the caller that document. `full_document_before_change` is now honoured and fills `ChangeEvent.full_document_before_change` with pre-images the caller may read. See [docs/watch.md](docs/watch.md#deletes).
- Dates, Decimal128, UUIDs, regular expressions, geo points and min/max keys sent by the SDKs were rejected with `InvalidArgument: unsupported value type` (a Go `time.Time`, for example), and stored dates, decimals, UUIDs, binary data and regexes were returned as strings. They now map to and from their BSON types in documents, filters and updates, and rules see dates as CEL timestamps.
- `ListDocuments` ignored `sort`; results are now sorted.
- `Watch` rejects a `start_at_operation_time` with negative or too-large seconds or a negative increment with `InvalidArgument`, instead of wrapping it into a different oplog time. `cluster_time` is left off an event whose increment is outside the protobuf `nanos` range (over 999,999,999), so JSON encoding cannot fail on it.
- `--idempotency-ttl` is clamped to between 1 second and about 68 years when creating or updating (collMod) the TTL index, so a sub-second or huge value no longer expires keys immediately or overflows.
- Checked type assertions and an explicit ignored error on change-stream close (static analysis findings from 2.0.0).

## [2.0.0] - 2026-12-19

### Added
- **Resumable subscriptions.** `Watch` sends an event-less response with its starting resume token as soon as it opens, and a heartbeat with the latest post-batch token whenever it has sent nothing for `--watch-heartbeat` (default 10s), including while rules are dropping events. Reconnecting with `resume_after` set to the last token delivers every missed change. `start_after` and `start_at_operation_time` are now honoured, and events carry `cluster_time` (oplog seconds, increment in `nanos`).
- `OutOfRange` from `Watch` means the resume point has left the oplog (`ChangeStreamHistoryLost`, `ChangeStreamFatalError`, `InvalidResumeToken`): the client drops its token, watches again without a start point, and re-reads its data once the new stream sends its first response.
- Integration tests against a MongoDB replica set run in CI.
- **Idempotent writes.** `CreateDocument`, `UpdateDocument`, `DeleteDocument`, `InsertMany`, `UpdateMany` and `DeleteMany` accept an optional `idempotency_key`. A retry with the same key from the same caller returns the first result without writing again, so `$inc` and `$push` are safe to retry. The write and the key commit in one transaction (needs a replica set). Keys are kept for `--idempotency-ttl` (default 24h) in `mongorpc_internal.idempotency_keys`, which stores only ids, counts and hashes. See [docs/idempotency.md](docs/idempotency.md).

- `docs/rules.md` documents the rules variables and how reads are checked.

### Changed
- **Read rules are checked per document.** For `GetDocument`, `ListDocuments`, `RunQuery`, `BatchGetDocuments` and `Watch`, a `read` rule that uses `existing` is evaluated against each returned document: lists and queries drop documents the caller may not read, batch gets report them as missing, and `GetDocument` returns `PermissionDenied`. Previously the rule was evaluated once with no document, so `existing.owner == auth.userId` failed every read with an internal error, and a guarded rule such as `!has(existing.owner) || ...` let every document through. Rules that do not use `existing` are still checked once per request.
- `CountDocuments`, `Distinct`, `Aggregate` and `FindOneAnd*` against a read rule that uses `existing` now return `PermissionDenied` instead of `Internal`.
- Inserting a document whose `_id` already exists returns `AlreadyExists` instead of `Internal`, so clients can tell a replayed insert from a failure.

### Fixed
- Nested documents in `GetDocument`, `ListDocuments`, `RunQuery` and `BatchGetDocuments` results were returned as strings such as `[{tag a}]`; they are now maps.
- `Watch` events had no `fullDocument` or `documentKey`, and read rules that use `existing` denied every event, because nested documents were decoded as `bson.D`.

### Security
- `Watch` pipelines from callers subject to rules may contain only `$match` stages; other stages could rewrite `fullDocument` before rules were checked.
- A malformed resume token, or more than one start point, is rejected with `InvalidArgument` instead of silently watching from now.

## [1.2.0] - 2026-12-19

### Added
- **MCP server for AI agents** (`--mcp`): a stateless Streamable HTTP [Model Context Protocol](docs/mcp.md) endpoint at `/mcp` with `find`, `count`, `aggregate` and `list_collections` tools, plus `insert_documents`, `update_documents` and `delete_documents` with `--mcp-allow-writes`. Tool calls run through the full interceptor chain, so JWT/API-key auth, security rules, rate limiting and the circuit breaker apply to agents exactly as to SDK clients. `$where`, `$function` and `$accumulator` are always refused. `--mcp-max-results` caps results (default 100).

## [1.1.0] - 2026-12-19

### Added
- **Browser and edge support**: the server now speaks gRPC, gRPC-Web and the Connect protocol (protobuf or JSON) on one port, using connect-go with vanguardgrpc. Existing gRPC clients keep working unchanged.
- `--cors-origins` / `CORS_ORIGINS` to allow browser calls from other origins.
- Standard `grpc.health.v1.Health` service and gRPC reflection v1 (v1alpha kept).

### Security
- **Identity comes only from verified credentials.** The rules engine no longer reads `x-user-id`, `x-user-email` or `x-is-admin` from client metadata. `auth.*` in rules is filled from a verified JWT (`sub`, `email`, signed `admin` claim, all other claims under `auth.claims`) or from the admin key/secret. An API key authenticates a service and carries no user identity or admin rights.
- **JWT verification.** Bearer tokens are now verified (HS256/384/512, `exp` required, optional issuer and audience) using `--jwt-secret`, `--jwt-issuer` and `--jwt-audience`. Previously any non-empty token was accepted.
- **Deny by default.** Every MongoRPC method has an explicit rules mapping and anything unmapped is denied. `CountDocuments`, `Distinct`, `BulkWrite` (per operation), `FindOneAnd*` (read plus write), `InsertMany` (per document) and the collection, index and database management RPCs are now checked. Requests without a database are no longer skipped.
- **Streaming RPCs are enforced.** `RunQuery`, `Aggregate`, `BatchGetDocuments`, `Watch` and `WatchDatabase` are checked before the handler runs. Aggregations also need read access to `$lookup`, `$graphLookup` and `$unionWith` collections, and `$out`, `$merge` and raw stages need admin.
- Admin key comparison is constant-time, and the server refuses to start if the rules engine cannot be created.

### Added (security)
- Circuit breaker is wired into the server (`--circuit-breaker-threshold`, default 5, 0 disables; `--circuit-breaker-timeout`, default 30s).

### Breaking
- Clients that sent `x-user-id` or `x-is-admin` headers alongside an API key must switch to signed JWTs, or admin key/secret, for identity.
- Collection, index and database management RPCs, `WatchDatabase`, and aggregations with `$out`, `$merge` or raw stages need a verified admin or an explicit `admin` rule.

## [1.0.1] - 2026-12-19

### Security
- Updated Go dependencies (grpc, otel, mongo-driver, x/net, x/crypto and others) to clear Dependabot alerts; Go 1.26 is now required.

### Added
- Official container image `ghcr.io/mongorpc/mongorpc` for linux/amd64 and linux/arm64, with SBOM and build provenance.
- CI for tests, vet and Docker build on every pull request.

## [1.0.0] - 2026-01-05

### Added
- **Rules Engine**: Added comprehensive CEL-based rules engine for granular access control.
  - `--rules` flag to load rules from YAML file.
  - Support for `CreateDocument` and `UpdateDocument` (with operator inspection) rules.
  - `admin` role bypass for privileged access.
- **Admin API**: Implemented full Admin SDK support.
  - API Key authentication (`X-Admin-Key`, `X-Admin-Secret`).
  - Schema management (Create/Drop Collection, Create Index).
- **Service Layer**: Introduced robust service layer with resilience patterns.
  - **Resilience**: Added Circuit Breaker, Caching, Retry mechanisms, and Pagination for reliable operations.
  - **Query Builder**: Added support for complex queries including `limit`, `sort`, `filters`, and `text search`.
- **CRUD Operations**: Expanded CRUD capabilities.
  - Added `InsertMany` and `BulkInsert` for high-throughput data ingestion.
  - Added specific methods for `ReplaceDocument`, `UpdateDocument`, and `DeleteDocument`.
- **Authentication**: Added API Key authentication for client connections.
- **Observability**: Added Prometheus metrics server (default port `:9099`).
- **CI/CD**: Added Nightly GitHub Workflow and automated Docker Hub release process.

### Changed
- **Real-time Sync**: Enhanced Change Streams architecture for reliability.
  - Added support for `updateLookup` to ensure full document availability in snapshots.
  - Server-side rule evaluation for secure change streams.
- **Dependencies**: Updated MongoDB Driver and gRPC dependencies.
- **Refactoring**: Significant refactoring of Server and Client for better modularity (v2 proto, middleware integration).

### Fixed
- **Port Conflicts**: Resolved issues with dynamic port allocation and binding.
- **Client Stability**: Fixed nil pointer dereference issues in client.
- **Bugs**: Fixed issue `RVV-B0012`.
