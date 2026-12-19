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
set to the changed document (`fullDocument`, looked up for updates; only
`_id` for deletes). Changes the caller may not read are dropped.

Callers that are subject to rules may send only `$match` stages in
`WatchRequest.pipeline` (typed, or a raw stage whose only key is `$match`). Verified admins may send any stage.
