# Security rules

Rules are CEL expressions, one per collection and operation, loaded from a
YAML file with `--rules`. A request is allowed only when its rule returns
`true`; operations without a rule fall back to the default, which is deny.
Verified admins (admin key and secret, or a JWT with `admin: true`) bypass
rules.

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

## Write rules see the request, not the stored document

`create`, `update` and `delete` rules are checked once per request, before
the write, with `incoming` set to the new document (create) or the update
operators (update, for example `incoming['$set']`). They do not get
`existing`, so a rule cannot yet say "only the owner may update or delete
this document". A write rule that reads `existing` fails to evaluate and the
call is refused.

What you can enforce today:

- On create, stamp ownership: `incoming.owner == auth.userId`.
- On update, stop ownership changes: `!('$set' in incoming && 'owner' in incoming['$set'])`.
- Restrict update and delete to signed-in users, a role claim (`auth.claims.role == 'editor'`), or admins.
- For writes that must be owner-only, send them through your backend with admin credentials, or keep each user's data in a collection only they can write.

Per-document checks for update and delete are planned.
