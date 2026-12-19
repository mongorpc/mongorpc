# Resumable subscriptions

`Watch` streams the changes to one collection. Streams survive disconnects:
a client that reconnects with the last resume token it saw receives every
change it missed, in order.

## What the server sends

| Response | `event` | `resume_token` |
| --- | --- | --- |
| Right after the stream opens | empty | the stream's starting point |
| A change the caller may read | the change | the point just after it |
| Heartbeat, after `--watch-heartbeat` (default 10s) with nothing sent | empty | MongoDB's latest post-batch token |

Heartbeats also go out while rules are dropping events, so a client whose
changes are all filtered still has a recent resume point.

Events carry `cluster_time`: the oplog timestamp, with seconds in `seconds`
and the oplog increment in `nanos`, so it can be passed back as
`start_at_operation_time`.

## Starting points

Set at most one of these in `WatchRequest.options`:

- `resume_after`: a token from `WatchResponse.resume_token`. Resumes after it.
- `start_after`: like `resume_after`, but also works after an `INVALIDATE` event (collection dropped or renamed).
- `start_at_operation_time`: a `cluster_time` from an event.

A token that is not valid BSON, or more than one start point, returns
`InvalidArgument`.

## Client contract

Every MongoRPC SDK follows the same rules:

1. Keep the latest `resume_token` from any response, with or without an event.
2. On `Unavailable`, `DeadlineExceeded`, `Internal` or a dropped connection, reconnect with exponential backoff (0.5s doubling to 30s, with jitter) and `resume_after` set to that token.
3. On `OutOfRange`, the resume point has left the oplog. Drop the token and open a new stream without a start point. Once that stream sends its first response (the token sent on open), re-read the data the app shows. Re-reading only after the new stream is open means no write can fall between the re-read and the stream's start. Hold the events that arrive while the re-read runs and apply them, in order, after installing its result, so an older re-read cannot overwrite a newer change.
4. On `Unauthenticated`, `PermissionDenied` or `InvalidArgument`, stop and report the error.

A resumed stream can repeat the last change the client already handled, so
apply changes idempotently, keyed by `document_key`.

How long a token stays usable depends on the oplog window of your MongoDB
deployment. Size the oplog for the longest time a client may stay offline.

## Rules

Each change is checked against the collection's `read` rule with `existing`
set to the changed document: `fullDocument` for inserts and replaces, the
looked-up current document for updates, and the deleted document for deletes
(see below). Changes the caller may not read are dropped.

### Deletes

A delete event has no `fullDocument`, so the server needs the document as it
was before the delete (its *pre-image*) to check a rule such as
`existing.owner == auth.userId`. By default (`--watch-pre-images`, on), the
first `Watch` of a collection by a caller subject to rules turns on
`changeStreamPreAndPostImages` for that collection with `collMod`, and every
rule-checked stream asks MongoDB for pre-images. The owner then receives the
delete and nobody else does. This needs MongoDB 6.0 or later and a database
user allowed to run `collMod`.

Without a pre-image (pre-images off, MongoDB 5.x, a failed `collMod`, or a
pre-image that has expired), a delete is sent when either:

- this stream already sent the caller an insert, update or replace of that document, or
- the read rule allows a document holding only `_id` (rules that read no other field, such as `auth.userId != ''`).

Other deletes are dropped, so a live query can keep showing a document that
was deleted before the stream saw it change. Keep pre-images on for live
queries under owner rules.

Pre-images are stored in `config.system.preimages` and removed with the
oplog entries they belong to; set the cluster parameter
`changeStreamOptions.preAndPostImages.expireAfterSeconds` to expire them
sooner. Turning them on is a `collMod`; turn them off the same way with
`changeStreamPreAndPostImages: {enabled: false}`.

Set `options.full_document_before_change` to `WHEN_AVAILABLE_BEFORE` or
`REQUIRED_BEFORE` to also receive the pre-image in
`ChangeEvent.full_document_before_change`. Under rules, it is sent only when
the caller may read it, so the earlier state of a document that changed
owners stays hidden.

Callers that are subject to rules may send only `$match` stages in
`WatchRequest.pipeline` (typed, or a raw stage whose only key is `$match`). Verified admins may send any stage.
