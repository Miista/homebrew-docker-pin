# The updater contract

What a queue requires of an updater, so a different one can be written.

`duva-v4/updater` is the reference implementation — it pulls, rewrites the pin,
recreates the container and commits. It is not the only possible one. An updater
that opens a pull request, writes to a config service, or files a ticket for a
human is equally valid, and this document exists so that writing one does not
mean reading the reference updater's source to guess at what is required.

The whole of what the queue knows is below. If something is not here, the
queue does not rely on it, and an updater may do anything it likes about it.

## What an updater is

Something that takes "this service should move from A to B" and makes it so,
by whatever means it considers applying.

Three endpoints, one payload type, one line format. Everything else — a
registry, a container, a working tree — belongs to the updater and the queue
must never learn about it.

**Completed means the updater did its job**, not that the host is running a new
image. A pull-request updater completes when the pull request exists. This is
the single most important thing to get right when writing one: reporting
`completed` for work that has not happened is how an entry leaves a queue
having changed nothing.

## Endpoints

The updater is reached by the queue on its own host network. It is not
published, so the token below says who is asking rather than hiding what is
said.

### `POST /v1/apply`

Take one piece of work. Authenticated with `Authorization: Bearer <token>`
when the updater was given one.

Request body:

```json
{
  "service": "gluetun",
  "file":    "/compose/optiplex/media/docker-compose.yml",
  "image":   "qmcgaw/gluetun",
  "from":    "sha256:8e92dcb…",
  "to":      "sha256:a2d9649…",
  "tag":     "latest",
  "digest":  "sha256:a2d9649…"
}
```

| field | meaning |
|---|---|
| `service` | the compose service name |
| `file` | the compose file it is declared in — not necessarily the project root, since `include:` is resolved. Carried so the updater need not re-derive what the queue already knows. |
| `image` | the base reference, no tag, no digest |
| `from`, `to` | the change. **Tags** for a version change; **digests** for a moving tag whose digest moved. |
| `tag` | the tag to follow afterwards. Carried separately from `to` because the tag is an *instruction*, not a description of what is pinned: a digest move leaves it alone, a version change sets it. |
| `digest` | what to end up on, when the queue knows it. Empty for a version change, where the updater resolves it by pulling the tag. |

Answer, `200`:

```json
{ "stream": "/v1/stream/gluetun" }
```

`stream` may be absolute or relative to the updater's base. **The queue
follows it and never constructs it**, so an updater is free to key its streams
however it likes — by service, by a run id, by anything.

Returning `200` means *accepted*, not *done*. An apply takes minutes; a caller
holding the request open for it would time out long before the work finished.

Refuse with any non-2xx and a plain-text or JSON body saying why. A refusal
here means the work never began, and the queue leaves the entry queued.

### `GET /v1/stream/…`

Progress, as newline-delimited plain text, flushed as it happens.

```
pulling qmcgaw/gluetun@sha256:a2d9649… for gluetun
pinned gluetun to qmcgaw/gluetun:latest@sha256:a2d9649…
recreating gluetun
committing "gluetun: latest digest moved"
status: completed
```

(That is the reference updater's wording, shown to make the shape concrete. None
of it is required — only the last line is.)

Unauthenticated in the reference updater, deliberately: it returns nothing when
no work is running, so there is no session to guess at, and guarding it would
mean a token for reading a log that is about to be shown to whoever asked for
the update anyway. An updater may guard it if it prefers.

The stream has two readers with different needs — the queue, which must
recognise the end, and a person watching a UI, who should see something
readable. Everything before the terminal line is relayed verbatim and the
queue does not parse it. Write whatever a person would want to read.

**The terminal line** is the last thing written, and the stream ends after it:

```
status: completed
status: failed: the container refused the new image
status: deferred: the repository has uncommitted changes
status: blocked: missing migrations
status: rolled_back: it is unhealthy; the healthcheck said: connection refused
status: held: not enough space on /snapshots for relay's snapshot
```

Only `completed`, `failed`, `deferred`, `blocked`, `rolled_back` and `held`
are terminal. `deferred`
means nothing was done because a precondition does not hold *yet* (a dirty
working tree); the queue keeps the entry, raises no failure notification, and
offers it again later. `blocked` (duva v5) means nothing was done because the
release is on the blocklist -- checked once its digest is known, after the
pull for a version change; the reason is the block's. The queue settles the
entry as blocked, notifies nobody and does not retry. An updater with no
blocklist never answers it.

`rolled_back` (duva v5) means the work was done, the result failed the
updater's verification, and it was undone: what ran before runs again and
nothing was recorded. The reason says why it failed. The queue blocks the
release's digest (actor `duva`, the reason as the block's), settles the
entry and **notifies**. `held` (duva v5) means nothing was done, because a
precondition only a person can fix does not hold -- no room for a
snapshot, say. The queue keeps the entry and offers it again like
`deferred`, but unlike `deferred` it **notifies**, once per entry. An
updater that neither verifies nor snapshots never answers either; a queue
too old to know them leaves them as progress, and its timeout catches it.
**A status nobody defined is not
terminal** — a typo would otherwise read as success, where leaving it as
progress means the queue's timeout catches it.

`failed` may carry a reason after a second colon-space. It is shown to a
person, so write it for one.

### `GET /v1/ready`

Whether work offered *now* would be attempted.

```json
{ "ready": false, "reason": "the repository has uncommitted changes, and applying commits — commit or stash them and this clears on its own" }
```

Unauthenticated: it names no service and carries no secret, and the UI must be
able to show why a button is grey without holding a token.

This exists because a UI that offers a button for work the updater would refuse
is worse than one that greys it — the person has already decided by the time
they find out. The reference updater answers `false` when its repository has
uncommitted changes, because applying commits and committing on top of
somebody's half-finished edit is never wanted.

Answer `{"ready": true}` if there is nothing that would stop you. An updater
that cannot tell should say ready rather than claim to be broken.

`reason` is shown to a person verbatim and is **not** parsed. Say what is
wrong and, if you can, what clears it.

Note what this is *not*: it is not "is the repository clean". That is the
reference updater's reason, and the contract must not learn it — an updater that
opens a pull request has no working tree to be dirty. What every updater can
answer is whether it would take work.

Answer it **per call**, not from a cache. What blocks an updater usually stops
blocking it without anything restarting, and a cached `false` leaves a button
grey after the cause is fixed.

### `GET /v1/applicable/<service>`

Whether this updater would act on **one service** right now.

```json
{ "applicable": false, "reason": "its container is not running, and updating it would start it" }
```

Unauthenticated, for the same reason as `/v1/ready`.

`/v1/ready` asks whether you would take work at all; this asks about one
service. A host can be perfectly ready and still have a service nothing should
be done to. The queue asks before it queues, so a service you refuse produces
no row on the page and no notification — and is offered again, with whatever
accumulated meanwhile, the first time you say yes.

The reference updater answers `false` for a service whose container is not
running. Somebody stopped it, the compose file still declares it, and applying
would recreate the container — which starts it. A service coming back on its
own as a side effect of an image update is not something anyone asked for.

Note what this is *not*: it is not "is the container running". That is the
reference updater's reason, and an updater that opens a pull request has no
containers at all and should answer `true` for everything. What every updater
can answer is whether it would act.

Answer `{"applicable": true}` if nothing stops you. **An updater that does not
serve this endpoint is treated as applicable**, so adding it is optional and a
404 costs nothing — the queue reads any non-200 as yes. Refusing work because a
check could not be made would silently stop queueing everything.

Answer it **per call**, not from a cache, for the same reason as `/v1/ready`:
a container starts without anything restarting.

### `GET /healthz`

`200` and anything in the body. For a container runtime, so unauthenticated.

## What the queue does about all this

It calls `/v1/apply`, follows the `stream` it is given, tees the lines to
whoever is watching, and waits for a terminal line.

It runs a **timeout** — `DUVA_QUEUE_UPDATE_TIMEOUT`, 30 minutes by default. That
is the only thing it has to believe about work it did not do: an updater that
died mid-apply would otherwise hold its entry out of the queue forever,
invisible to the person who could have noticed.

An approved entry **leaves the queue when it is accepted**, not when it
finishes. The queue answers "what needs a decision", and this one has had its
decision. If the apply fails, the watcher reports the tag again and it comes
back — which is the protocol working, not state being lost.

The queue never retries an apply itself. Retry is a property of the watcher
running again.

## Versioning

The `/v1` in the paths is load-bearing. The contract is the only thing the two
sides share, so it is the only thing with a compatibility obligation, and that
is what lets the queue and the updater be released independently rather than
in lockstep.

- **Adding a field is backwards compatible.** An older updater ignores what it
  does not recognise; an older queue ignores what it is sent.
- **Renaming or removing one is not**, and means a `/v2` served alongside
  `/v1` until both sides have moved.

So: add freely, never rename in place.

## Writing one: the short version

1. Accept `POST /v1/apply`, return `{"stream": "…"}`, start working.
2. Write progress lines a person would want to read.
3. Finish with `status: completed` or `status: failed: why`.
4. Answer `GET /v1/ready` honestly.
5. Answer `GET /healthz`.

And the one rule that is not an endpoint: **only say `completed` when you have
actually done your job**, whatever that means for you. The queue believes
you, and the entry is gone from the queue either way.

## Deployment, for an updater that touches a repository

Not part of the contract — an updater that touches no repository can ignore all
of it — but the reference updater carries requirements worth knowing about
before writing a similar one. See `duva-v4/README.md`: it must run as the user
that owns the repository and be in the `docker` group, and it checks both at
startup rather than discovering them halfway through an apply.
