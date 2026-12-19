# duva v5: verify an update, and undo it when it fails

Status: design, not built. Branch `duva-v5-snapshot-verify`.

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
7. Passed: **commit** the pin (moved here from before verify), delete the
   snapshot. Status `completed`.
8. Failed: **roll back**:
   1. stop and remove the new container;
   2. restore files: a helper with the old container's mounts (the saved
      inspect output) deletes each listed path and extracts the tar;
   3. create and start a container from the saved configuration on the
      **old image** (still in the image store; pulled by digest if not);
   4. restore through `restore.cmd`, once the old container runs;
   5. write the old pin back. Nothing is committed: the file ends as it was;
   6. delete the snapshot;
   7. status **`rolled_back`** with the reason (the last healthcheck output).
9. Rollback itself fails (any step in 8): stop, keep the snapshot, status
   `failed` with a reason that names the snapshot directory. The pin stays
   written and uncommitted, which already blocks that service and no other
   (`IsClean`), so nothing tries again on top of it.

A service with a healthcheck and no snapshot label gets 6–8 without the
restore steps: verified, and on failure the old image comes back on
whatever data the new one left. That is the operator's statement that the
service is stateless.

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
- **Lifetime: one update.** Deleted when the update completes or is rolled
  back. Kept only when a rollback failed, until the operator removes it.
  Restic is the long-term backup; these are not.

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

UI: none required for v1 (statuses are shown as text); `make test-ui` still
runs before tagging.
