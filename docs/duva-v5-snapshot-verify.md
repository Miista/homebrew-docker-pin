# duva v5: verify an update, and undo it when it fails

Status: built on branch `duva-v5-snapshot-verify` (2026-12-19). Where the
build came out differently from this note, "As built" at the end says so.
Files only in v1; the cleanup phase was added to the design on 2026-12-19.

## Why

duva applies an update and calls it done once the replacement container
starts (`updater/transaction.go`: "From here the update is true whatever else
happens"). It never looks at the service again and never undoes anything.
That is why the happier relay -- the channel the operator reaches Claude
through -- is not on `duva.auto`: a release that starts but does not work
locks the operator out until someone notices, and its database migrations
mean the previous image may not run on what the new one left behind.

This adds, for services that opt in:

1. a **snapshot** of the files the service declares, taken while it is
   stopped for the update;
2. a **verdict** from the container's own Docker healthcheck, watched for a
   window after the update;
3. on a failed verdict, a **rollback**: the files put back, the previous
   image back, the pin back, the release **blocked**, the operator
   **notified**.

It reverses v4's "No rollback" for opted-in services only. That rule was
about a failed *recreate*, where duva cannot know what state the container
is in. Here the recreate succeeded and duva holds both the old container's
configuration and its image, so going back is a known step, not a guess.

## What the operator writes

Everything is on the service, read from the running container like the rest
of policy (`dockerapi.Labels`).

```yaml
happier-relay:
  healthcheck:                       # the verdict; required with duva.snapshot.files
    test: ["CMD-SHELL", "curl -fsS -m 5 http://localhost:3005/health | grep -q '\"status\":\"ok\"'"]
    interval: 30s
    timeout: 10s
    retries: 3
    start_period: 60s
  labels:
    duva.snapshot.files: /data                        # container paths, comma-separated
    duva.verify.window: 2m          # optional; default interval × retries, here 30s × 3 = 90s
```

| label | means |
|---|---|
| `duva.snapshot.files` | container paths to copy while the container is stopped; turns verification and rollback on |
| `duva.verify.window` | how long the updated container must stay healthy once it is (Go duration); default its healthcheck's `interval` × `retries` |

**A service is verified if and only if it has `duva.snapshot.files`**, and
then it must have a healthcheck. A healthcheck alone changes nothing: most
come with the image, nobody chose them as a verdict on an update, and 35
containers on one host and 15 on the other have one. Such a service is
applied exactly as before.

Refused by name, before the pull (`failed`, the label named): a path in
`duva.snapshot.files` that is not under one of the container's mounts (a
typo would otherwise snapshot nothing and restore nothing, silently);
`duva.snapshot.files` with no healthcheck; `duva.verify.window` without
`duva.snapshot.files`; and the snapshot command labels (`duva.snapshot.take`,
`duva.snapshot.restore`, `duva.snapshot.image`, `duva.snapshot.cmd`,
`duva.restore.cmd`): only `duva.snapshot.files` is supported.

### Decisions this format carries

- **The label decides, nothing is guessed.** An image's declared `VOLUME`s
  are a good hint for jellyfin's `/config` and a bad one for navidrome's
  `/music`; duva may *suggest* them later, never act on them.
- **Restore replaces each listed path whole.** A listed path is emptied
  before the snapshot is extracted, so anything the new version created
  there is gone too. This matters for SQLite: a `-wal` file the new version
  left next to the restored database would corrupt it. List the directory
  (`/data`), not the database file, unless you know the service never runs in
  WAL mode.
- **The verdict is the healthcheck.** It is what the operator already wrote,
  what `docker ps` shows and what autoheal acts on. A separate verify
  command would be a second definition of "working".

## The apply, step by step

New steps marked **(new)**. Unchanged steps keep today's behaviour.

1. Precheck, pull, blocklist (unchanged).
2. **(new) Space.** The listed paths' size (measured by a helper, below)
   plus 10% must fit on `/snapshots`. If not: nothing is done, the update is
   **held** and the operator notified.
3. Write the pin (unchanged).
4. Recreate, split in two:
   1. stop the old container;
   2. **(new) File snapshot:** a helper container with
      `VolumesFrom: [old container]` sees exactly its mounts at their
      container paths, and writes `tar -c` of the listed paths into the
      snapshot directory. Run as root so ownership and modes are kept;
      duva itself stays non-root, as today. The container is stopped, so the
      copy is consistent.
   3. remove the old container, create and start the new one (unchanged).
      The old container's inspect output is kept in memory for the rollback,
      not only in the `/tmp` dump.
5. **(new) Verify.** Poll the new container's `State`: it must reach
   `healthy` within `start_period` + `interval` × `retries` + 1m, then stay
   `healthy` for the window: `duva.verify.window`, or by default the
   healthcheck's own `interval` × `retries` (Docker's 30s and 3 where it
   leaves them out, so 90s) -- how long Docker takes to call a failing
   container unhealthy. It fails on `unhealthy`, on a stop, or on a
   restart (`RestartCount` or `StartedAt` changing) -- whatever caused it,
   autoheal included: a container that did not run continuously did not
   pass. Progress goes to the stream ("verifying: healthy for 30s of 90s"),
   and the verdict to the stream and duva's log.
6. Passed: **commit** the pin (moved here from before verify). Status
   `completed`.
7. Failed: **roll back**:
   1. stop and remove the new container;
   2. create a container from the saved configuration on the **old image**
      (still in the image store; pulled by digest if not), not started;
   3. put the files back: a helper with `VolumesFrom` that container empties
      each listed path and extracts the tar;
   4. start it;
   5. write the old pin back. Nothing is committed: the file ends as it was;
   6. status **`rolled_back`** with the reason (the last healthcheck output).
8. Rollback itself fails (any step in 7): stop, keep the snapshot, status
   `failed` with a reason that names the snapshot directory. The pin stays
   written and uncommitted, which already blocks that service and no other
   (`IsClean`), so nothing tries again on top of it.
9. **Clean up**, once it is settled which version runs (below).

## Cleanup

Commit and cleanup are separate phases. Commit records what was decided;
cleanup runs once it is settled which version runs, and removes what the
host no longer needs. duva never used to remove the image it replaced: the
optiplex SSD reached 86% on ~400 stale images (~120 GB, removed by hand
2026-12-17). This fixes it where it starts.

| outcome | commit | cleanup |
|---|---|---|
| passed (step 6) | commit the pin | delete the snapshot; **keep** the current and the previous image, **sweep** the repository's other unused images; delete snapshots kept for this service |
| rolled back (step 7) | old pin written back, nothing committed | delete the snapshot; remove the **new** image: it no longer runs, and its release is blocked, so it is not pulled again. No sweep |
| rollback failed (step 8) | as step 8 | **none**: the snapshot, the old image and the new image all stay for the operator. No sweep |
| not verified (no `duva.snapshot.files`) | settled at the successful recreate: commit | keep the current and the previous image, sweep the rest; delete snapshots kept for this service |

- **After a successful update, two images of the service's repository are
  kept and the rest swept.** Kept: the image the new container runs, and
  the one the old container ran (its id from the inspect the recreate
  already does), for a fast rollback by hand. Swept: every other local
  image of the same repository (the service's image name without tag or
  digest, matched by any tag or digest the image carries) that no
  container uses, running or stopped -- those are not even tried. When the
  old and new ids are equal there is one image to keep, and the sweep still
  runs. Without the previous image's id nothing is swept.
- **The sweep runs only right after a successful update, for that one
  repository.** There is no nightly or periodic sweep: what built up of a
  repository is cleared the first time one of its services is updated.
- **Two known catches.** (a) A repository two services follow: updating X
  sweeps the previous image Y kept, since nothing runs it; Y's current
  image is in use and safe. (b) An image of the repository pulled by hand
  and not yet run is removed too.

- **A snapshot kept by a failed rollback is deleted by the next successful
  update of the same service**, verified or not: the service is in a known
  good state again, so it is obsolete. Everything under
  `/snapshots/<project>/<service>/` goes except `.partial-*` (being written,
  or the startup sweep's). Only that project's and service's directory,
  never another's; keyed by the directory, so it works after the service
  dropped `duva.snapshot.files`; nothing without a `/snapshots` mount. Only
  on success: a rolled-back or failed update deletes nothing older.

- **Best effort.** A cleanup failure is written to the stream and never
  changes the terminal status: the update, or its rollback, has already
  happened.
- **By image id, never forced** (`DELETE /images/{id}?force=false`), so
  Docker itself refuses an image another container uses or that carries
  another tag (an id with several tags of the repository is refused, and
  said on the stream). Only images of the repository of the service just
  updated are ever removed; after a rollback, only its new image, read from
  the replacement before it is removed.
- duva's own self-update is left out, like verification and snapshots.

## The contract

Two terminal statuses join `completed`, `failed`, `deferred` and `blocked`
(`docs/update-contract.md`):

| status | the queue |
|---|---|
| `rolled_back: why` | blocks the release's digest (actor `duva`, the reason as the block's), settles the entry, **notifies** |
| `held: why` | keeps the entry and offers it again like `deferred`, but **notifies** once per entry |

`held` is not `deferred` with a flag: `deferred` is defined as raising no
notification, and a full disk is something the operator must hear about.
An updater that does neither never answers them; an older queue that does
not know them leaves them as progress and its timeout catches it, as the
contract already says of any undefined status.

## Storage

A new mount, `/snapshots`, on each host's duva. Snapshots never leave the
host they were taken on.

```
/snapshots/<compose project>/<service>/<UTC time>-<old digest, 12>/
    manifest.json
    files.tar.gz          from duva.snapshot.files
/snapshots/<compose project>/<service>/.partial-<UTC time>/   while being written
```

- Named after the **old** digest: the data belongs to the version that wrote
  it, and a restore pairs it with that image.
- Written under `.partial-` and renamed when complete, so an interrupted
  snapshot is never taken for a whole one. Leftover `.partial-` directories
  are removed at start.
- `manifest.json` records project, service, from/to image and digest, the
  labels used, each listed path with its host source and size, and the
  archive's sha256. It is enough to restore by hand without duva.
- gzip, not zstd: the image is alpine, whose busybox `tar` already has it.
- The helper needs the **host** path of `/snapshots` to bind it; duva reads
  it from its own container's mounts (it already finds its own container for
  self-update). The helper runs duva's own image, found the same way.
- **Lifetime: one update.** Deleted by the cleanup when the update completes
  or is rolled back. Kept only when a rollback failed, until the operator
  removes it or the next update of that service succeeds. Restic is the
  long-term backup; these are not.

## Not in this version

- duva's own container: its update goes through the self-update helper,
  which this does not touch. It is never verified or snapshotted.
- A manual "apply without a snapshot" override on the page, for a held
  update (deferred by the operator).
- Suggesting `snapshot.files` from an image's `VOLUME`s.
- A database in another container than the service being updated
  (paperless → paperless-db): label the database's own service.
- **Command-based snapshots** (a dump and a restore command instead of a
  file list) were designed and deliberately left out to keep v1 simple. The
  open questions were where the command runs and how it gets its tools: in
  the running service (which cannot get a new mount, and whose restore then
  runs on the failed version's data), or in a helper while the service is
  stopped -- duva's Alpine/musl image, with tools reached through the
  service's mounts, or an image the operator names. Their labels are
  refused by name until that is settled.

## Tests (each rule held by one)

Unit, against the `Docker` fake in `updater`:
- a service without a healthcheck completes as today, with nothing new
- a service with a healthcheck and no `duva.snapshot.files` is not verified:
  completed right after the recreate, no waiting, no rollback on a later
  unhealthy status
- a healthy window completes and commits; the snapshot is gone
- the default window is the healthcheck's interval × retries (Docker's
  defaults when it leaves them out), and `duva.verify.window` overrides it
- unhealthy → `rolled_back`, the old image recreated, the files put back
  before it starts, the pin restored, no commit
- a restart inside the window fails it, healthy before and after
- not enough space → `held`, nothing touched, no pin written
- the file snapshot failing → the old container put back, `held`
- a rollback step failing → `failed`, snapshot kept, pin left written
- a listed path under no mount is refused
- the snapshot command labels are refused by name

Gate:
- `rolled_back` blocks the digest and notifies; `held` notifies once and retries

Integration (`-tags integration`, local registry and daemon):
- a release whose healthcheck fails is rolled back, and the restored file has
  the old content while the new version's extra file is gone
- the same with a passing healthcheck completes and leaves no snapshot; the
  previous image is still there, and an older image of the repository,
  seeded and unused, is gone
- with a kept snapshot of the service seeded (a `<UTC>-<digest12>`
  directory with a manifest and an archive), a passing update deletes it,
  leaves another service's and a `.partial-` that appeared while duva ran,
  and leaves no snapshot of its own; a `.partial-` seeded before duva
  started is gone by its startup sweep
- the same seeded snapshot survives an update that is rolled back

Cleanup, in `updater`:
- success, verified or not → the current and previous images are kept and
  an older unused image of the same repository is removed
- an image of the repository a stopped container uses is not removed
- an image of another repository is never touched
- a Hub image written `docker.io/...` in compose is swept like one written
  as the daemon lists it (and, in `dockerapi`, the normalization table:
  `docker.io/`, `index.docker.io/`, `registry-1.docker.io/`, `library/`,
  other registries and `host:port` unchanged, a digest-only image found)
- old and new image ids equal → that one image is kept, the sweep still runs
- rolled back → only the new image is removed, no sweep
- rollback failed → both images and the snapshot remain
- a removal Docker refuses → the status is unchanged
- a kept snapshot is deleted by the next successful update of that service,
  verified or not; it survives a rolled-back update; another service's kept
  snapshot, and a `.partial-` one, are untouched; nothing is deleted without
  a `/snapshots` mount

UI: none required for v1 (statuses are shown as text); `make test-ui` still
runs before tagging.

## As built

Choices the code forced, or gaps this note left, decided the smallest way:

- **Also refused by name:** a `duva.verify.window` that is not a Go
  duration above zero, a listed path that is not absolute, and a
  `duva.snapshot.files` that names no path.
- **The healthcheck is the container's effective one** (the compose file's,
  or the image's), but it only matters once `duva.snapshot.files` is set.
- **No `/snapshots` mount** on duva, for a service with
  `duva.snapshot.files`: `held`, like no space.
- **The file snapshot failing** (step 4.2, e.g. the disk filling mid-tar):
  the old container is started again, the pin written back, and the update
  is `held`. A failed remove of the old container (4.3) is put back the same
  way and is `failed`.
- **A replacement that cannot be created or will not start** is rolled back
  like one that fails verification: duva holds the old configuration either
  way. When it could not even be created, no container ran the new image,
  so there is no id to remove and the cleanup leaves the new image.
- **The files are put back onto the previous version created and not
  started** (7.2–7.4), through `VolumesFrom` that container, rather than
  onto a helper given the saved mounts before it is created: the same
  mounts, and the previous version never runs on what the failed one left.
- **The digest a rollback blocks:** a digest move carries it; for a version
  change the entry has none, so the queue resolves what the tag points at
  now, as blocking from the page does. The updater pulled that tag minutes
  earlier. Without one the entry is still settled as blocked.
- **`held` is announced once per entry** by a `held` event in its history,
  so a restart does not announce it again. Like `deferred`, an unattended
  one is retried with the same backoff and a click is not.
- **The default window is the healthcheck's `interval` × `retries`**
  (changed after duva 5.10.0, where it was 5m). What verification asks is
  that the container becomes healthy and does not then fail or restart;
  Docker calls a failing container unhealthy after `interval` × `retries`,
  so watching longer proves nothing more and holds the apply lock. The
  effective values are used, Docker's defaults (30s, 3) filled in where the
  healthcheck leaves them out. `duva.verify.window` still overrides it.
- **Every step of an apply goes to duva's log as well as the stream**, at
  info, prefixed with the service as duva's other lines are and with a
  `service` field: the snapshot taken (where, and its size), verifying
  started, passed or failed (with what the healthcheck last said), each
  rollback step, and the cleanup (snapshot deleted, the previous image
  kept, each image swept or refused, kept snapshots deleted). So `docker
  logs duva` tells what an update did, not only how it ended. Progress
  ticks ("verifying: healthy for 30s of 90s") are at debug. A step carries
  only what the stream already shows a person: image references, paths,
  healthcheck output.
- **The sweep matches a repository by every tag and digest an image
  carries**, listed by duva rather than through the daemon's `reference`
  filter, so an image known only by digest (what pulling a pinned
  reference leaves) is found as surely as a tagged one.
- **A Docker Hub repository is one repository however it is written.**
  Both sides are normalized before they are compared: a leading
  `docker.io/`, `index.docker.io/` or `registry-1.docker.io/` is dropped,
  and so is `library/` for an official image. So `docker.io/library/nginx`,
  `library/nginx` and `nginx` match, and the happier relay, written
  `docker.io/happierdev/relay-server` in compose and listed as
  `happierdev/relay-server` by the daemon, is swept. Any other registry
  (`ghcr.io`, `lscr.io`, `registry.guldmund.dk`, `localhost:5000`) is
  compared exactly as written; the daemon lists those with their host.
  Nothing broader: no prefix or substring is a match.
- **Kept snapshots are found by directory** (`<project>/<service>`, with
  `_` for a container with no compose project, as when they are written),
  and deleted by duva itself, not a helper: the directories and the
  manifest are duva's, and the archive is a file in them.
