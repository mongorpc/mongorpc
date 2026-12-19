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
  - path: "app/todos"
    operation: update
    allow: "existing.owner == auth.userId && !('$set' in incoming && 'owner' in incoming['$set'])"
  - path: "app/todos"
    operation: delete
    allow: "existing.owner == auth.userId"
```

## Variables

| Variable | Contents |
| --- | --- |
| `auth.userId`, `auth.email`, `auth.isAdmin`, `auth.claims` | From the verified JWT (`sub`, `email`, `admin`, all claims). Empty for anonymous callers. |
| `auth.method` | How the caller authenticated: `jwt` (signed with `--jwt-secret`), `oauth` (from `--oauth-issuer`), `api_key`, `admin_key`, or empty for anonymous callers. |
| `auth.scopes` | Scopes granted to an OAuth access token (from `scope` or `scp`), as a list. Empty for other callers, so `"todos:write" in auth.scopes` is always safe to write. |
| `request.database`, `request.collection`, `request.documentId`, `request.operation` | The request. |
| `incoming` | The document or update being written. |
| `existing` | The stored document a read returns, or an update or delete changes (see below). An empty map when there is none. |

## Read rules are checked per document

A `read` rule that uses `existing` is evaluated against every document a read
returns, with `existing` set to that document:

- `ListDocuments` and `RunQuery` return only the documents the caller may read. A `limit` applies before this filtering, so a page can hold fewer documents than asked.
- `BatchGetDocuments` reports unreadable documents as missing.
- `GetDocument` of an unreadable document returns `PermissionDenied`.
- `Watch` drops changes to documents the caller may not read, checking deletes against the deleted document (see [watch.md](watch.md#deletes)).

`CountDocuments`, `Distinct`, `Aggregate` and the `FindOneAnd*` RPCs have no
single document to check, so a read rule that uses `existing` denies them with
`PermissionDenied`. Give such collections a separate path for aggregate data,
or call them as an admin from your backend.

A read rule that does not use `existing` (for example `auth.userId != ''`) is
checked once per request, before the query runs.

Add an index on the fields your rules check (such as `owner`), and filter on
them in your queries: rules filter results, they do not rewrite your query.

## Update and delete rules are checked per document

An `update` or `delete` rule that uses `existing` is evaluated against every
document the write would change, with `existing` set to that document and
`incoming` to the update operators (for example `incoming['$set']`):

- `UpdateDocument` and `DeleteDocument` of a document the caller may not change return `PermissionDenied` and change nothing. A missing document matches nothing, as before.
- `UpdateMany` and `DeleteMany` (and the MCP `update_documents` and `delete_documents` tools) check every matching document first. If any is denied, the whole call returns `PermissionDenied` and nothing is written, so filter on the owner field: `{owner: <me>}`. At most 1,000 documents can be changed per call this way; more returns `FailedPrecondition`.
- An upsert that inserts is checked with `existing` as an empty map. `existing.owner == auth.userId` then fails and denies it; allow inserts with `existing.size() == 0 || existing.owner == auth.userId`, and guard `incoming` as needed.

Each document is written only while it is exactly as it was when the rule
was checked. If it changed in between, it is read and checked again, so a
concurrent change of owner cannot slip through; a document that keeps
changing returns `Aborted`. A multi-document write is not atomic: if a
document changes to one the caller may not touch after the first check,
the call stops with `PermissionDenied` after writing the documents before
it. Use an `idempotency_key` to make the write one transaction.

`FindOneAndUpdate`, `FindOneAndReplace`, `FindOneAndDelete` and `BulkWrite`
against an update or delete rule that uses `existing` return
`PermissionDenied`.

An update or delete rule that does not use `existing` (for example
`auth.userId != ''`) is checked once per request and cannot tell owners
apart: any signed-in user could change any document.
