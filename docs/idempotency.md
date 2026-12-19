# Idempotent writes

A client that loses the reply to a write cannot tell whether the write
happened. Retrying `$set` or a replace is harmless, but retrying `$inc` or
`$push` can apply it twice. An idempotency key removes that risk.

## Use

Set `idempotency_key` on `CreateDocument`, `UpdateDocument`,
`DeleteDocument`, `InsertMany`, `UpdateMany` or `DeleteMany`. Use a new random
key (for example a UUID) for each logical write, and send the same key on
every retry of it.

- The first request with a key writes and stores its result.
- A repeat with the same key and the same request, from the same caller,
  returns the stored result without writing again. `CreateDocument` returns
  the document with the `_id` from the first call. `UpdateDocument` with
  `return_document` returns the document as it is now.
- The same key with a different request returns `FAILED_PRECONDITION`.
- Keys are scoped to the caller (JWT subject, API key or anonymous) and the
  RPC, so two users can never see each other's results.
- Keys are at most 128 characters and cannot be combined with `transaction`.

## How it works

The write and a record of its key commit in one MongoDB transaction, so
either both happen or neither does. If two requests with the same key race,
one commits and the other is rolled back; a retry of the loser returns the
winner's result. Transactions need a replica set or sharded cluster; on a
standalone server a request with a key fails with `FAILED_PRECONDITION`.
Requests without a key are unchanged.

Records live in `mongorpc_internal.idempotency_keys`. They hold the key's
hash, a hash of the request, ids and counts, never document contents. A TTL
index deletes them after `--idempotency-ttl` (env `MONGORPC_IDEMPOTENCY_TTL`,
default `24h`). A retry after that window writes again.

The JS SDK's offline outbox sets a key on every queued write, so a write
replayed after a dropped connection applies once.
