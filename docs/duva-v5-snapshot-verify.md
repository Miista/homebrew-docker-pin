# duva v5: verify an update, and undo it when it fails

Status: built on branch `duva-v5-snapshot-verify` (2026-12-19). Where the
build came out differently from this note, "As built" at the end says so.
The cleanup phase was added to the design on 2026-12-19.

## Why

duva applies an update and calls it done once the replacement container
starts (`updater/transaction.go`: "From here the update is true whatever else
happens"). It never looks at the service again and never undoes anything.
That is why the happier relay -- the channel the operator reaches Claude
through -- is not on `duva.auto`: a release that starts but does not work
locks the operator out until someone notices, and its database migrations
mean the previous image may not run on what the new one left behind.

This adds, for services that opt in:

1. a **snapshot** of the state the service declares, taken just before the
   update;
2. a **verdict** from the container's own Docker healthcheck, watched for a
   window after the update;
3. on a failed verdict, a **rollback**: the snapshot restored, the previous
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
  healthcheck:                       # the verdict: no healthcheck, no verification
    test: ["CMD-SHELL", "curl -fsS -m 5 http://localhost:3005/health | grep -q '\"status\":\"ok\"'"]
    interval: 30s
    timeout: 10s
    retries: 3
    start_period: 60s
  labels:
    duva.snapshot.files: /data                        # container paths, comma-separated
    duva.verify.window: 5m                            # optional, default 5m
```

or, for state that must be dumped by the service itself:

```yaml
paperless-db:
  labels:
    duva.snapshot.cmd: pg_dump -Fc -U paperless paperless
    duva.restore.cmd: pg_restore --clean --if-exists -U paperless -d paperless
```

| label | means |
|---|---|
| `duva.snapshot.files` | container paths to copy while the container is stopped |
| `duva.snapshot.cmd` | run in the container before the update; its **stdout** is the snapshot |
| `duva.restore.cmd` | run in the container to restore; the snapshot is its **stdin** |
| `duva.verify.window` | how long the updated container must stay healthy (Go duration) |

`files` and `cmd` may both be set. `snapshot.cmd` without `restore.cmd` is
refused by name, as is a path in `snapshot.files` that is not under one of
the container's mounts (a typo would otherwise snapshot nothing and restore
nothing, silently).

### Decisions this format carries

- **The label decides, nothing is guessed.** An image's declared `VOLUME`s
  are a good hint for jellyfin's `/config` and a bad one for navidrome's
  `/music`; duva may *suggest* them later, never act on them.
- **A command speaks through stdout and stdin, not a mounted directory.**
  `docker exec` cannot add a mount to a running container, and a dump to a
  file inside the container would need cleaning up and space there.
  `pg_dump` and `mysqldump` write to stdout by default; `pg_restore` and
  `mysql` read stdin.
- **Restore replaces each listed path whole.** A listed path is deleted
  before the snapshot is extracted, so anything the new version created
  there is gone too. This matters for SQLite: a `-wal` file the new version
  left next to the restored database would corrupt it. List the directory
  (`/data`), not the database file, unless you know the service never runs in
  WAL mode.
- **No verification without a healthcheck.** The healthcheck is what the
  operator already wrote, what `docker ps` shows and what autoheal acts on.
  A separate verify command would be a second definition of "working".

## The apply, step by step

New steps marked **(new)**. Unchanged steps keep today's behaviour.

1. Precheck, pull, blocklist (unchanged).
2. **(new) Space.** For `snapshot.files`, the listed paths' size (measured
   by the helper, below) plus 10% must fit on `/snapshots`. If not: nothing
   is done, the update is **held** and the operator notified.
3. **(new) Command snapshot**, while the old container still runs:
   `snapshot.cmd` through exec, stdout to `cmd.out`. A non-zero exit, or a
   disk filling mid-dump, holds the update the same way.
4. Write the pin (unchanged).
5. Recreate, split in two:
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
6. **(new) Verify.** Poll the new container's `State`: it must reach
   `healthy` within `start_period` + `interval` × `retries` + 1m, then stay
   `healthy` for the window. It fails on `unhealthy`, on a stop, or on a
   restart (`RestartCount` or `StartedAt` changing) -- whatever caused it,
   autoheal included: a container that did not run continuously did not
   pass. Progress goes to the stream ("verifying: healthy for 2m of 5m").
7. Passed: **commit** the pin (moved here from before verify). Status
   `completed`.
8. Failed: **roll back**:
   1. stop and remove the new container;
   2. restore files: a helper with the old container's mounts (the saved
      inspect output) deletes each listed path and extracts the tar;
   3. create and start a container from the saved configuration on the
      **old image** (still in the image store; pulled by digest if not);
   4. restore through `restore.cmd`, once the old container runs;
   5. write the old pin back. Nothing is committed: the file ends as it was;
   6. status **`rolled_back`** with the reason (the last healthcheck output).
9. Rollback itself fails (any step in 8): stop, keep the snapshot, status
   `failed` with a reason that names the snapshot directory. The pin stays
   written and uncommitted, which already blocks that service and no other
   (`IsClean`), so nothing tries again on top of it.
10. **Clean up**, once it is settled which version runs (below).

A service with a healthcheck and no snapshot label gets 6–8 without the
restore steps: verified, and on failure the old image comes back on
whatever data the new one left. That is the operator's statement that the
service is stateless.

## Cleanup

Commit and cleanup are separate phases. Commit records what was decided;
cleanup runs once it is settled which version runs, and removes what the
host no longer needs. duva never used to remove the image it replaced: the
optiplex SSD reached 86% on ~400 stale images (~120 GB, removed by hand
2026-12-17). This fixes it where it starts.

| outcome | commit | cleanup |
|---|---|---|
| passed (step 7) | commit the pin | delete the snapshot; remove the **old** image |
| rolled back (step 8) | old pin written back, nothing committed | delete the snapshot; remove the **new** image: it no longer runs, and its release is blocked, so it is not pulled again |
| rollback failed (step 9) | as step 9 | **none**: the snapshot, the old image and the new image all stay for the operator |
| no healthcheck (not verified) | settled at the successful recreate: commit | remove the old image (there is no snapshot) |

- **Best effort.** A cleanup failure is written to the stream and never
  changes the terminal status: the update, or its rollback, has already
  happened.
- **By image id, never forced** (`DELETE /images/{id}?force=false`), so
  Docker itself refuses an image another container uses or that carries
  another tag. That keeps images duva did not put there safe, such as one
  built locally and run on demand. duva removes only the image of the
  service it just updated, by the id that service's container ran: the old
  id from the inspect the recreate already does, the new one read from the
  replacement before a rollback removes it.
- **Nothing is removed when the old and new ids are equal**: a digest move
  can resolve to the same image on this architecture.
- duva's own self-update is left out, like verification and snapshots.
- After a passed update the old image is gone from the host, so a later
  rollback by hand pulls it again by digest.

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
    cmd.out               from duva.snapshot.cmd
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
  self-update).
- **Lifetime: one update.** Deleted by the cleanup when the update completes
  or is rolled back. Kept only when a rollback failed, until the operator
  removes it. Restic is the long-term backup; these are not.

## Not in this version

- duva's own container: its update goes through the self-update helper,
  which this does not touch. It is never verified or snapshotted.
- A manual "apply without a snapshot" override on the page, for a held
  update (deferred by the operator).
- Suggesting `snapshot.files` from an image's `VOLUME`s.
- A database in another container than the service being updated
  (paperless → paperless-db): label the database's own service.

## Tests (each rule held by one)

Unit, against the `Docker` fake in `updater`:
- a service without a healthcheck completes as today, with nothing new
- a healthy window completes and commits; the snapshot is gone
- unhealthy → `rolled_back`, the old image recreated, the pin restored, no commit
- a restart inside the window fails it, healthy before and after
- not enough space → `held`, nothing pulled-in touched, no pin written
- `snapshot.cmd` exiting non-zero → `held`
- a rollback step failing → `failed`, snapshot kept, pin left written
- `snapshot.cmd` without `restore.cmd` is refused by name
- a listed path under no mount is refused

Gate:
- `rolled_back` blocks the digest and notifies; `held` notifies once and retries

Integration (`-tags integration`, local registry and daemon):
- a release whose healthcheck fails is rolled back, and the restored file has
  the old content while the new version's extra file is gone
- the same with a passing healthcheck completes and leaves no snapshot

Cleanup, in `updater`:
- passed → the old image is removed
- rolled back → the new image is removed
- rollback failed → both images and the snapshot remain
- a removal Docker refuses → the status is unchanged
- a service without a healthcheck → the old image is removed after the commit
- old and new image ids equal → nothing is removed

UI: none required for v1 (statuses are shown as text); `make test-ui` still
runs before tagging.

## As built

Choices the code forced, or gaps this note left, decided the smallest way:

- **Refused, like the other two refusals:** a snapshot label on a service
  with **no healthcheck** (it would never be verified, so never restored);
  `duva.restore.cmd` without `duva.snapshot.cmd`; a `duva.verify.window`
  that is not a Go duration above zero; a listed path that is not absolute.
  Refused means `failed` before the pull, with the label named.
- **The healthcheck is the container's effective one**, so a `HEALTHCHECK`
  in the image opts a service in as well as one in the compose file. Set
  `healthcheck: disable` to opt out.
- **No `/snapshots` mount** on duva, for a service that asks for a
  snapshot: `held`, like no space.
- **The file snapshot failing** (step 5.2, e.g. the disk filling mid-tar):
  the old container is started again, the pin written back, and the update
  is `held`, as a failing `snapshot.cmd` is. A failed remove of the old
  container (5.3) is put back the same way and is `failed`.
- **A replacement that cannot be created or will not start** is rolled back
  like one that fails verification: duva holds the old configuration either
  way. When it could not even be created, no container ran the new image,
  so there is no id to remove and the cleanup leaves the new image.
- **"Once the old container runs" (8.4) means once it is healthy**: a
  restore into a database that is still starting fails for reasons that
  are not the snapshot's.
- **Commands run through the container's `sh -c`**, so a label is a command
  line as written.
- **The digest a rollback blocks:** a digest move carries it; for a version
  change the entry has none, so the queue resolves what the tag points at
  now, as blocking from the page does. The updater pulled that tag minutes
  earlier. Without one the entry is still settled as blocked.
- **`held` is announced once per entry** by a `held` event in its history,
  so a restart does not announce it again. Like `deferred`, an unattended
  one is retried with the same backoff and a click is not.
- The progress lines are on the stream only, not in duva's log.
