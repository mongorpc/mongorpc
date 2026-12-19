# Security rules

Rules are CEL expressions, one per collection and operation, loaded from a
YAML file with `--rules`. A request is allowed only when its rule returns
`true`; operations without a rule fall back to the default, which is deny.
Verified admins (admin key and secret, or a JWT signed with `--jwt-secret`
that has `admin: true`) bypass rules. Access tokens from an external OAuth
issuer (`--oauth-issuer`) never grant admin, whatever their claims say.

```yaml
rules:
  - path: "app/todos"          # database/collection, or "*/*" for any
    operation: read
    allow: "existing.owner == auth.userId"
  - path: "app/todos"
    operation: create
    allow: "auth.userId != '' && incoming.owner == auth.userId"
```

## Variables

| Variable | Contents |
| --- | --- |
| `auth.userId`, `auth.email`, `auth.isAdmin`, `auth.claims` | From the verified JWT (`sub`, `email`, `admin`, all claims). Empty for anonymous callers. |
| `auth.method` | How the caller authenticated: `jwt` (signed with `--jwt-secret`), `oauth` (from `--oauth-issuer`), `api_key`, `admin_key`, or empty for anonymous callers. |
| `auth.scopes` | Scopes granted to an OAuth access token (from `scope` or `scp`), as a list. Empty for other callers, so `"todos:write" in auth.scopes` is always safe to write. |
| `request.database`, `request.collection`, `request.documentId`, `request.operation` | The request. |
| `incoming` | The document or update being written. |
| `existing` | The stored document a read returns (see below). |

## Read rules are checked per document

A `read` rule that uses `existing` is evaluated against every document a read
returns, with `existing` set to that document:

- `ListDocuments` and `RunQuery` return only the documents the caller may read. A `limit` applies before this filtering, so a page can hold fewer documents than asked.
- `BatchGetDocuments` reports unreadable documents as missing.
- `GetDocument` of an unreadable document returns `PermissionDenied`.
- `Watch` drops changes to documents the caller may not read (see [watch.md](watch.md)).

`CountDocuments`, `Distinct`, `Aggregate` and the `FindOneAnd*` RPCs have no
single document to check, so a read rule that uses `existing` denies them with
`PermissionDenied`. Give such collections a separate path for aggregate data,
or call them as an admin from your backend.

A read rule that does not use `existing` (for example `auth.userId != ''`) is
checked once per request, before the query runs.

Add an index on the fields your rules check (such as `owner`), and filter on
them in your queries: rules filter results, they do not rewrite your query.
