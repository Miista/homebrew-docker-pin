# CLAUDE.md

Two Docker CLI plugins, `docker pin` and `docker unpin`, and **duva**, which
watches pinned services and applies the updates each one's policy allows. The
repo is also the Homebrew tap it ships through, so the module path is
`github.com/Miista/homebrew-docker-pin`.

Commands are in the `Makefile`. Integration tests (`-tags integration`) run
against a local registry and daemon and contact nothing upstream, so they work
offline; `go run ./test/sandbox <suite>/<scenario>` stands one scenario up by
hand.

## Modules

Six modules, because Go's `internal/` is invisible across a module boundary
and `docker pin` and duva share file-format code and nothing else. duva v4 and
v5 are a module each, side by side until v5 replaces v4 on both hosts, as v4
did v3. They
replace each other by relative path, not version: a version would mean tagging
a release to change one line.

`oci` is separate so its coverage is not mixed with the rest: its correctness
is bounded by somebody else's server behaving as documented. Replacing it with
a library was measured and is not worth it: go-containerregistry is 6.9MB and
48 modules, regclient 7.4MB and 20, against 7.4MB for the whole watcher, and
neither exposes Docker Hub's `tag_last_pushed`.

`oci/version` is split from `oci/registry` because `Classify` and
`CompareVersions` answer questions about text, and filing them under the
registry client made the v4 queue import one.

## Registry client

Every call site shares **one** `http.Client`. A client per call means no
connection reuse and one DNS lookup per registry operation; a check across ~45
services then looks like a flood to a resolver. diun does exactly this and
exhausts Pi-hole's 1000-queries-a-minute default in 40 seconds, failing ~140
jobs with "server misbehaving" (Go's rendering of a REFUSED reply, which reads
like the registry's fault and is not). Held by
`TestConnectionsAreReusedAcrossCalls`.

`Classify` returns unknown when two tags cannot be compared, and duva treats
that as major: a change it cannot measure is not one to make unattended.

## duva v4

Released under its own `duva-v4/vX.Y` tags, separate from the CLI's.
See `docs/duva-v4-watch-queue-update.md`.

v4 reads two `duva.*` labels: `duva.auto` (how big a change applies
unattended) and `duva.soak` (how old a release must be first; per service, no
host default). A soaking release is an ordinary queue entry with
`ReleaseAt` set, released by the queue's reconcile tick, not a separate list.
The soak counts from the watcher's publish time, so the build cache's
`Created` is what the integration suite's soak test controls for.
`pin.SelectCandidate` is not on this path.

- **watcher** knows nothing about versions: not semver, not calver. Its only
  state is one timestamp, so losing it costs a noisy run, not a rebuild.
- **queue** holds no docker socket and talks to no registry.
- **updater** is the only one that depends on `docker pin`.
  - **No rollback** (v4; v5 rolls back a service with `duva.snapshot.files`
    that fails verification, see duva v5). Everything answerable is answered in a
    precheck before the pull. A failed recreate is left alone: recreating stops and removes the old
    container before creating the replacement, so one error covers the old
    container running, gone, or a new one that will not start, and restoring
    the pin is wrong in some of those. `IsClean` then blocks the next apply.
  - **Never recreates its own container.** An update naming the updater is
    handed to a one-shot `update self-update` helper copied from its own
    container; recreating in place stops the process mid-apply and leaves the
    host with no updater (both hosts, 2026-10-14). Held by
    `TestV4TheUpdaterUpdatesItself`.
  - **Must run as the user that owns the repository, in the `docker` group**
    (GID is host-specific). Root leaves root-owned files in the bind mount,
    makes git report dubious ownership, and loses the commit identity in
    `.git/config`. See `duva-v4/README.md`.
- **`internal/updater`** is the contract (`docs/update-contract.md`). The queue
  may not know that applying involves a registry, a container or git, because
  an updater that opens a pull request touches none of them. `completed` means
  the updater did its job, not that the host runs a new image.
- **`internal/detectevent`** supports one webhook shape at a time: a gate that
  sniffs between formats carries translators for watchers nobody runs.
- **ui** holds no compose file, socket or registry credentials. Queues are
  configured, not discovered, with tokens in per-host `DUVA_QUEUE_TOKEN_<HOST>`
  and never in the list, so the list is not a secret. It refuses to start with
  no queues, because "nothing waiting for approval" is the most misleading
  sentence it can print. An unreachable queue suppresses that reassurance.
  Its Update button is the authority to replace a container, so the whole
  handler sits behind the `authy` sign-in gate (`DUVA_UI_OIDC_*`, or a local
  account; `DUVA_UI_AUTH_DISABLED` turns it off); only `/healthz` is public.
  `ui/gate_test.go` pins that nothing is approved without a session. The gate
  needs a writable `/app/data` and is why `duva-v4/go.mod` is on Go 1.26.

Each binary has its own Dockerfile because each needs different things; the
build context is the repo root since modules replace siblings by relative path.

## duva v5

v4's components in one process: `duva serve`. Released as one image,
`ghcr.io/miista/duva`, from `duva-vX.Y.Z` tags (see Releases). See
`docs/duva-v5-one-binary.md` and `duva-v5/README.md`.

- **The same responsibilities, enforced by packages instead of processes.**
  `watcher`, `gate` (the queue), `updater` and `webui` are the v4 binaries as
  packages; `cmd/duva` connects them. The watcher hands findings to
  `Gate.Handle`, the queue applies through `updater.Server.Local()`, and the
  page reads its own host's queue through `ui.LocalQueue`. The rules above
  about what watch, queue and updater may know still hold.
- **Nothing inside a host talks over a network.** No `/v1/notify`, no updater
  HTTP API, no internal URLs or tokens. One host is the hub
  (`mode: hub`), the rest agents (the default): the API on 8080 exists only
  for the hub's page; the page is on 8081, apart, because the page is
  published and the API is not. The self-update helper still serves its
  progress over HTTP, read with `update.WatchURL`.
- **Policy is read from the running container's labels** (`dockerapi.Labels`,
  by `container_name`), not the compose file: a label edited but not
  deployed has not taken effect. The pin still comes from the file. This is
  only safe because recreate is the API clone, which takes nothing but the
  image from the file; `compose up -d <service>` would deploy undeployed
  edits along with it. Held by `TestV5PolicyComesFromTheRunningContainer`.
- **Auth is OIDC, always.** The page refuses to start without all four
  `ui.oidc.*` settings, and v4's `DUVA_UI_AUTH_DISABLED`,
  `DUVA_UI_LOCAL_ENABLED` and `DUVA_UI_AUTH_PUBLIC_PATHS` are refused by name
  (`settings.Gone`). The API refuses to start without `api_token`. The page runs in the process
  holding the docker socket; that risk was accepted (see the design note).
- **Each component recovers from its own panic**; three in ten minutes takes
  the process down. Container events poke the queue's reconcile; the tick is
  the fallback.
- **Self-update needs nothing new:** the replacement's first reconcile drops
  the entry the helper's commit already satisfied.
- **duva's own update is applied last, and a restart resumes what it cut
  short.** Updating duva replaces the process, killing every apply waiting
  for the lock; Go's mutex promises no order, so on 2026-12-26 duva's update
  won the race against prowlarr's, released in the same run, and prowlarr's
  was never applied. The applier's `lock` makes duva's own update wait until
  nothing else is applying (the updater's `IsSelf`). `Release` clears an
  entry's clock before the apply starts, so an entry released by a process
  that then stopped was never due again; `Pending.Orphans` finds them (open,
  no clock, last event `released` or `held`), and the first release job
  after a restart hands them back, after the first sync and reconcile. A
  failed apply records a `failed` event so it is not taken for one. Held by
  `TestDuvasOwnUpdateIsAppliedLast` and
  `TestTheFirstReleaseAfterARestartResumesAnOrphan`.
- **State is one SQLite database**, `/data/duva.db` (`internal/store`,
  `modernc.org/sqlite`, numbered embedded migrations; never edit a released
  one). The queue is a row per release with a status and a history
  (`queue_events`): a deferred release (`duva.defer`; "soak" in the code) keeps
  its own clock, a release for a
  person supersedes older ones for a person, and applying supersedes
  everything older. The watcher's cutoffs and held findings are its own
  tables, which nothing references.
- **The sync brings the outside world into `services`; reconcile fits the
  entries to it.** The sync takes each service's image and tag from the
  compose file, never from docker's container list, which reports a
  container by image ID once its tag has moved on (grafana's image was
  recorded as `sha256`). A service is removed only when gone from the file
  *and* its container missing twice running; disabled, never deleted; a
  removed service's findings are refused with a 5xx, so the watcher holds
  them. An entry carries its own image, as found: a finding never rewrites
  its service. Reconcile makes everything in duva fit what the sync brought
  in: it drops an entry whose image or tag the file no longer follows, and
  `q.Refile` moves a waiting entry between a person and the release job when
  its policy changed since it was decided (the entry's `auto` is that
  policy, so a failed apply is not re-armed every tick). Reconcile never
  applies: it sets or clears a release time, and the release job is the one
  unattended path. Held by `TestAPolicyChangedOutsideDuvaReachesWhatWaits`.
- **`duva.auto` says what is applied unattended; `duva.defer` says when the
  next action happens, whatever it is.** Every release of a deferred service
  is held: when the deferral is over, one `duva.auto` covers (`Auto.Covers`) is
  applied, any other comes to a person and is announced then. The page
  splits held releases into Automatic (will apply) and Deferred (will come to
  you). Held by `TestADelayHoldsWhatWaitsForAPersonToo` and
  `TestADueReleaseNotCoveredComesToAPerson`.
- **`duva.ignore: "true"` switches a service off,** read from the running
  container: the watcher skips it, the sync records it (`services.ignored`)
  and keeps it out of what is tracked, reconcile drops what waits for it,
  and the handler turns its findings away with a 2xx. The page only lists
  ignored services; nothing there changes them. Held by
  `TestATickDropsWhatWaitsForAnIgnoredService`.
- **Tag rules are `duva.include_tags` and `duva.exclude_tags`, read from the
  running container like the rest of policy.** diun's names for them
  (`diun.include_tags`, `diun.exclude_tags`) are not read: a service that has
  one with no `duva.*` label beside it is refused by name in the log, because
  ignoring it would watch the service without a constraint somebody wrote. A
  `duva.*` label beside a leftover `diun.*` one is simply the rule. Held by
  `TestDiunsNamesAreRefusedNotIgnored` and `TestADuvaLabelWinsOverALeftoverDiunOne`.
  A rename reaches a container only when it is recreated, so renaming the labels
  in compose does nothing until then.
- **`/healthz` has three levels:** `ok`; `degraded` (a job failed
  `queue.FailingRuns` = 3 times in a row; on the hub, an agent unreachable or
  unwell), still a 200; `unhealthy` (the store unusable), the only 503,
  because that is what Docker's check and autoheal restart on. The hub
  reports the fleet but is unhealthy only for its own trouble. duva does not
  notify about its own health: a monitor reads `/healthz`.
- **No check at startup.** A deploy or restart used to be a full check of
  every registry; a check now is the schedule, Check…, or Run now. The
  integration suites ask v5 for one through `/v1/check-all`.
- **The blocklist is by index digest, per image, never by tag**, and is
  checked twice: at enqueue where the digest is known, and by the updater
  after the pull, which is the only point a version change's digest is
  certain. The contract's `blocked` status is that refusal. Held by
  `TestV5ABlockedReleaseIsNeverApplied`.
- **Every setting goes through configy** (`internal/settings`), from the
  environment only: `DUVA_SETTING_<KEY>`, else the default; an invalid value
  is an error. No exceptions, the repo, OIDC and tokens included. There is no
  stored fallback (0004 dropped the table): nothing edits settings from the
  page, so a store would be a second, invisible source, and would put
  secrets in the database. A hub's agents are `agents` (`host=url,...`)
  with `agent.<host>.token` each; an agent refuses the hub's settings
  (`settings.ModeOf`). An old name refuses to start
  (`settings.CheckRenamed`). configy needs Go 1.27.
- **An uncommitted edit blocks only its own service.** v4's whole-repo `IsClean`
  stopped every apply on a host while one compose file was being edited. v5
  asks about the service it would rewrite: its decoded block (anchors
  expanded, image left out), its image line, and its `env_file` and `extends`
  files. An edit to another service in the same file does not block; the
  commit is then built from HEAD with only the image line replaced, through a
  temporary index (`isolate.go`), so nothing of the edit is committed and the
  real index is untouched. A file git does not track, or with staged changes
  in it, is waited for whole. A clean file is committed the usual way (`--
  <file>`, so staged work elsewhere is never swept in), and the pull uses
  `--autostash` unless origin changes an edited file (hemma's rule). A failed
  recreate leaves the pin written and uncommitted, which blocks that service
  and no other. Held by `TestV5AnEditElsewhereDoesNotBlockAnApply`,
  `TestV5AnEditToAnotherServiceInTheSameFileDoesNotBlockAnApply` and
  `TestV5AnEditToTheServiceItselfWaits`. See `docs/duva-v5-dirty-repo.md`.
- **v4's "No rollback" holds for a failed recreate, not for a service with
  `duva.snapshot.files`.** That label, and only that label, turns on
  verification, and requires a healthcheck; a healthcheck alone (image-baked
  ones included) changes nothing. Such a service is snapshotted while
  stopped (a root helper from duva's own image, `VolumesFrom` the old
  container, `tar` of the listed paths into `/snapshots`), then verified
  after the recreate: healthy within `start_period + interval × retries +
  1m`, then for the window, with no stop or restart: `duva.verify.window`,
  or by default the healthcheck's own `interval × retries` (Docker's 30s
  and 3 where it leaves them out, so 90s), how long Docker takes to call a
  failing container unhealthy; watching longer proves nothing more.
  Held by `TestV5TheDefaultWindowIsTheHealthchecksIntervalTimesRetries`.
  The pin is committed only after that. On failure it is rolled back
  (replacement removed, the old configuration created on the old image,
  the files put back before it starts, old pin written back, nothing
  committed) and the terminal status is `rolled_back`, which the queue
  answers by blocking the digest as `duva` and notifying. A rollback that
  itself fails is `failed`, keeps the snapshot and leaves the pin written,
  so `IsClean` blocks that service. No room or no `/snapshots` mount is
  `held` (notified once per entry, retried like `deferred`). A label that
  cannot mean what it says is refused by name before the pull, the
  snapshot command labels (`duva.snapshot.take`, `.restore`, `.image`,
  `duva.snapshot.cmd`, `duva.restore.cmd`) included. Never duva's own
  container: the self-update helper applies with `realDocker`, which
  carries no `Verify`. Held by `TestV5AnUnhealthyReplacementIsRolledBack`,
  `TestV5AHealthcheckWithoutASnapshotLabelIsNotVerified`,
  `TestV5SnapshotCommandLabelsAreRefused` and
  `TestV5AReleaseThatFailsItsHealthcheckIsRolledBack`. See
  `docs/duva-v5-snapshot-verify.md`.
- **Cleanup is its own phase after the commit**, once it is settled which
  version runs. After a successful update, verified or not: the snapshot is
  deleted, the current and the previous image of the service's repository
  are kept, and every other local image of that repository no container
  uses (running or stopped) is swept; so is what is left under
  `/snapshots/<project>/<service>/` (snapshots a failed rollback kept),
  except `.partial-*`. After a rollback only the new image goes, no sweep;
  after a failed rollback nothing. The sweep runs only then, for that one
  repository; there is no periodic sweep. Known catches: a repository two
  services follow loses the other's kept previous image, and an image of
  it pulled by hand and not yet run goes too. By image id, never forced.
  Best effort: it never changes the terminal status. Held by
  `TestV5ASuccessfulUpdateKeepsTheCurrentAndPreviousImagesAndSweepsOlderOnes`,
  `TestV5AnImageAStoppedContainerUsesIsNotSwept`,
  `TestV5AnotherRepositorysImagesAreNeverSwept`,
  `TestV5AnImageDockerWillNotRemoveDoesNotChangeTheOutcome`,
  `TestV5AKeptSnapshotIsDeletedByTheNextSuccessfulUpdate` and
  `TestV5AKeptSnapshotSurvivesARolledBackUpdate`.
- An image that declares `VOLUME` broke two things in `dockerapi`, both fixed:
  `containerID` must match `/containers/<id>/`, not any 64-hex string, and
  `createSpec` must not bind what compose already put in `HostConfig.Mounts`.

## `docker pin` semantics

- **`pin` takes its digest from the running container first**, then the local
  image, then a pull. Pinning happens after a stack has been up a while, and in
  that window something else can re-pull the moving tag, so the local image
  could record a digest that never ran here. A `runningDigest` error is fatal:
  never silently fall through to a different digest. "No container" and "no
  repo digest" (locally built, pruned) fall through.
- **`upgrade` always pulls**, then pins under the same tag it pulled. It never
  relabels the tag from the digest.
- **`--all` plus a write**: pulls run concurrently, compose-file writes run
  sequentially so nothing races.

## The tag is the tag to follow

In `image: <name>:<tag>@sha256:<digest>` the **tag is an instruction** (which
stream this service tracks) and the **digest is the record** of what runs. One
field cannot be both, so the tag is never rewritten to describe what was
pinned. Only `docker pin upgrade <service> <version>` changes it, because that
is what was asked for.

Until 2026-08 pin and upgrade resolved a moving tag to a concrete version tag
with the same digest. That converted "track latest" into "pinned to 1.26
forever" and the service silently stopped updating. Guarded by
`TestPinInFile_KeepsMovingTag` and `hack/e2e-pin.sh`, which uses a real
registry; the unit tests fake digest lookups and cannot catch a tag rewrite.

## Index vs manifest digests (multi-arch)

`docker image inspect` returns the **index** (manifest-list) digest. Pinning it
is correct: it stays portable across architectures, where a per-arch digest
would lock to one. Consequences that are expected, not bugs:

- Two tags with byte-identical amd64 images can have different index digests
  (`latest` carries Windows images, `alpine` does not), so "already up to date"
  will not treat them as the same.
- Docker Hub's "Digest" column shows the per-arch manifest digest, which differs
  from the index digest recorded here.

## Releases

Two products, each with its own version numbers and its own tags; tagging
one never releases the other. As in homebrew-hemma (`ui-vX.Y.Z`).

| product | tag you push | workflow | publishes |
|---|---|---|---|
| docker pin | `cli-vX.Y.Z` | `release.yml` | GitHub release "cli vX.Y.Z", Homebrew formula, debs on Cloudsmith |
| duva | `duva-vX.Y.Z` | `duva-release.yml` | `ghcr.io/miista/duva:X.Y.Z` and `:latest`; GitHub release "duva vX.Y.Z" (notes only, no files) |

- **The open-source GoReleaser reads only plain semver,** so each workflow
  strips its prefix and passes the bare version as `GORELEASER_CURRENT_TAG`.
- **The CLI's release also pushes the bare `vX.Y.Z`** on the same commit:
  Go's module proxy and `go install ...@vX.Y.Z` read only those, and the
  formula's download URLs are built from it. A tag pushed with the workflow's
  token starts no workflow, so it cannot release twice; a bare `v*` pushed
  by hand releases nothing.
- **duva's GitHub release is notes only:** the image on ghcr.io is the
  artifact. The workflow writes the notes itself (the commits since the
  previous `duva-vX.Y.Z` tag, filtered like the CLI's changelog, and a
  compare link) and creates the release on the `duva-v` tag with `gh`;
  GoReleaser cannot, since the only tag it can parse is the bare version,
  which is not in git.
- **A manual run of either workflow is a dry run:** it builds with the
  version given and publishes nothing.
- Older tags (`vX.Y.Z` before `cli-`, `duva-v4/vX.Y`, `duva-v5/v5.0`) stay as
  they are.

## Conventions

- **Every UI change is backed by a mount check of all pages and tabs.**
  `make test-ui` loads the Queue, Automatic, Deferred and Jobs views of
  `cmd/uipreview` in headless Chromium, desktop and phone width, and fails on
  a page error, a console error, or `{{ }}` left on the page. Run it before
  committing a change to `page.html` or anything it renders, and before tagging
  a duva release; it is part of `make test`. A new page or tab goes into
  `VIEWS` in `hack/ui-mount/mount.mjs` in the same change. The unit tests do
  not run the page in a browser: 5.7.5 and 5.7.6 shipped a template petite-vue
  could not place, and the live page showed raw `{{ }}`.
- **A release is something someone puts out there; an update is something
  you choose to take.** A release is upstream: an image's new version or
  digest, there whether anyone runs it or not. What is found, and what is
  blocked (by image and digest, across services), is a release. An update is
  a release applied to one service, from one version to another. What waits
  in the Queue, Automatic and Deferred is an update. Words on the page,
  logs and docs keep the two apart.
- **Parse flags, then reject leftovers that are flag-shaped.** Never sniff
  `args[0] == "--all"` before checking argument counts: that is what let
  `pin --all --dry-riun` drop the mistyped flag and rewrite every compose file
  for real.
- New top-level plugin: new `cmd/docker-<name>`, registered in `Makefile`
  `BINARIES`, `.goreleaser.yaml` `builds`/`archives`, and the formula `install`
  line.
- Only the standard library plus `gopkg.in/yaml.v3`. The plugins need the
  `docker` CLI at runtime; duva does not, so its image carries only git.
- Base images are pinned by digest, and the released image must be built on the
  same base the integration suites build. The released v3 image stayed
  distroless-static long after duva needed git, so every test passed against an
  image nobody shipped.
- The formula installs into `#{HOMEBREW_PREFIX}/lib/docker/cli-plugins`, which
  is not a default Docker plugin dir, hence the `cliPluginsExtraDirs` caveat.
