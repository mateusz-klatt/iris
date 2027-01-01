# Public Iris hub

Before a deployment that needs console setup or recovery, arrange for the
owner to perform that operation in their own terminal and remain present
through the restart and sign-in checks. Take the backup before deploying. On a
fresh hub, owner `create` prepares a key and requires one restart; the owner
uses `activate` for a restored database without its key or a lost key. Agents
may prepare and rehearse but must not activate real accounts on the owner's
behalf. Passwords and machine credentials stay out of chat. The completed
public-hub cutover is recorded in [status.md](status.md).

The intended path is client HTTPS → Cloudflare HTTPS → Apache → HTTP on
127.0.0.1:7878. Use Cloudflare Full (strict), a valid origin certificate, and
WebSocket support. Disable caching and script rewriting/injection for this hostname;
Iris sends no-store and a CSP that permits only its own scripts. Cloudflare terminates
TLS and can see credentials and message content. This is a shared-trust service for
one developer or a small team, not a multi-tenant boundary (D13).

The browser console uses named accounts. Follow [console activation and
recovery](console-activation.md) before opening browser access. The owner
creates an operator with `iris admin console create <username>` and a new
password on protected stdin. Only a hub with no console account at all and no
console key prepares the key through `create`; its result states that the
operator was made, the key was prepared and `restart_required` is true.
Whoever deployed then restarts the hub. On every other hub `create` only makes
an account. `create` prepares no key when an account exists without a key or a
key exists without an account. For restore, key loss, or key preparation that
failed after the account creation transaction committed, the owner verifies
the operator's password with `iris admin console activate <username> <
/private/password`, then restarts. Create/reset/activate remove exactly one
final LF or CRLF from stdin as line framing before password validation; all
other bytes are preserved and HTTP password verification remains exact.
Deploying code does not prepare a missing key by itself. Open the hub's URL in
a browser (`http://127.0.0.1:7878/` by default for a local hub) and sign in
with a named account. Machine tokens grant no browser authority.

`iris serve` loads a separate protected 256-bit console key from
`<database>.console.key`, or the path selected by `--console-key-file`.
It creates no key during ordinary startup. Missing, unreadable, malformed or
owner-token-reusing material leaves browser authentication closed while agents,
authenticated doctor uploads and owner setup/recovery remain available.
An enabled operator is also required. Normal restarts retain that key, database
and each session's original twelve-hour absolute expiry; there is no hot reload.

Protect the database, owner token and independent console key separately in
backups. A restore can reinstate older passwords and grants. Restore a copy in
isolation with the old key withheld, activate a verified operator using fresh
key material and cleared sessions, then review restored authority through a
private literal-loopback named UI before public reopening. See the exact
[restore and rollback boundary](console-activation.md#restore-a-database-with-browser-access-isolated).
Local real-binary/browser/restore checks passed 44/44 on a modified checkout;
the expanded actual local Apache rollback rehearsal passed 73/73. See the
[provisional evidence and limits](research/console-activation-rehearsal-2026-11-09.md).
Final clean-candidate validation and target-deployment checks remain pending.

The files in `deploy/` are written for this topology. No release binary is needed:
the root `Dockerfile`'s `deploy` target builds the locked Node console and embeds it in a
CGO_ENABLED=0 Go binary. Its shared distroless runtime runs as uid/gid 65532 and contains
the binary at `/iris`, CA certificates and a writable `/data`, with `TMPDIR=/data`.
`deploy/compose.yaml` selects that target and uses Linux host networking
so the loopback listener is reachable by the host's Apache; no port is published.
The runtime stage in `Dockerfile` and `deploy/compose.yaml` declare a distroless exec-form
`HEALTHCHECK` running `/iris healthcheck --url http://127.0.0.1:7878/v1/status` (`interval: 30s`,
`timeout: 5s`, `retries: 3`, `start_period: 150s`). `iris healthcheck` reads no client config or
token, creates no session, adds no hub log line, and exits 0 only on HTTP 200 with
`{"status":"ok"}`. After a brief preflight port check, startup migrations and initial expiry run before `iris serve`
binds its serving listener, so connections are refused and absorbed by `start_period`; once
listening—including throughout the 120-second session recovery window—`GET /v1/status` immediately
returns HTTP 200 `{"status":"ok"}` without waiting on SQLite. What this cannot do: if a container changes `--listen`
or serves TLS directly, the default URL will not reach it unless the container overrides `--url`.
An `https://` URL succeeds only when the hub certificate chains to a CA already in the image, so
a private certificate fails the check. A healthy status shows only that `/v1/status` answered
`{"status":"ok"}` on loopback, not token, console, or migration health. The image check assumes
`serve` on `127.0.0.1:7878`, so a one-shot `docker run` of another command (`version`,
`token add`) is reported unhealthy if it runs long enough to be checked. Docker only reports
health: it does not restart an unhealthy container, and `restart: unless-stopped` acts only
when the process exits.
The named `iris-data` volume holds the database, WAL and token on local Linux storage.
Do not put it on WSL drvfs, NFS or another network filesystem. Keep volume backups
and the token private. A bind-mounted replacement must be writable by uid 65532.

### Pulling and verifying a release image

Every successful `v*` release-tag run also publishes `ghcr.io/mateusz-klatt/iris:<tag>`
for Linux amd64 and arm64. Stable ref names without `-` also update `:latest`;
RC and other prerelease tags publish only their version tag, still signed and attested.
The released image uses the root `Dockerfile`'s
`release` target with binaries from the release archives and the same runtime as `deploy`.
Since `v0.1.1` the public hub is deployed from this image, pinned by its index digest, through
the procedure below. Between releases it may run a `main` commit's CI image instead. Publication
alone does not change the running hub; a deploy changes the image that the host's compose file
names. Tagging and publishing a final release such as `v0.1.1` is the owner's decision.

Pull a version explicitly, or use `:latest` for the moving tag:

```sh
docker pull ghcr.io/mateusz-klatt/iris:v0.1.1
docker buildx imagetools inspect ghcr.io/mateusz-klatt/iris:v0.1.1
```

Record the top-level index `Digest` and compare it with the successful release image job's
output. Substitute it below. Authenticate GitHub CLI and log in with `docker login ghcr.io`
before OCI attestation verification. The owner must make the GHCR package public for
anonymous pulls; the workflow does not set package visibility.

```sh
tag='<tag>'
IMAGE='ghcr.io/mateusz-klatt/iris@sha256:<index-digest>'
commit=$(gh api "repos/mateusz-klatt/iris/commits/$tag" --jq .sha)
identity="https://github.com/mateusz-klatt/iris/.github/workflows/release.yml@refs/tags/$tag"
cosign verify "$IMAGE" \
  --certificate-identity "$identity" \
  --certificate-oidc-issuer 'https://token.actions.githubusercontent.com'
gh attestation verify "oci://$IMAGE" \
  --repo mateusz-klatt/iris \
  --cert-identity "$identity" \
  --cert-oidc-issuer 'https://token.actions.githubusercontent.com' \
  --source-ref "refs/tags/$tag" \
  --source-digest "$commit"
docker pull "$IMAGE"
```

Run only the verified digest. The certificate identity already names the workflow and the tag. gh
refuses `--cert-identity` together with `--signer-workflow`: gh 2.81.0 and 2.103.3 both rejected
that pair while `v0.1.2` was verified. `--source-digest` ties the attestation to the tag's
commit, and a wrong commit fails. Add `--bundle-from-oci` to check the copy of the attestation
stored in the registry instead of GitHub's. See the
[release permissions and verification limits](release.md#release-container-image),
[Cosign verification](https://docs.sigstore.dev/cosign/verifying/verify/) and
[GitHub attestation verification](https://cli.github.com/manual/gh_attestation_verify).
The index signature covers both referenced platforms, but neither check proves safe
behaviour, owner approval or what is running on the public hub. Docker does not enforce
verification. A failed signing or attestation step can leave a pushed image; require both
checks before using it. Version tags can move, and an older stable tag can update
`latest`; prereleases never update it. Publication does not configure TLS,
provision accounts or prepare backups; keep the deployment safeguards below.

### Deploying the public hub from a release image

The hub's machine does other work, so it compiles nothing. Since `v0.1.1` the public hub is
deployed from the signed release image on GHCR, pinned by its index digest: the machine pulls the
image that a `v*` tag run published, and verifies it. Between releases, a commit on `main` can be
deployed from the image CI built for it, with weaker evidence
([below](#deploying-a-main-commit-between-releases)).

A compose file on the host defines the service. It lives outside this repository, and this document
does not reproduce it. For a release it names the image by digest, as
`image: ghcr.io/mateusz-klatt/iris@sha256:<index-digest>`. Its runtime settings must match the
`iris` service in `deploy/compose.yaml`: host networking, the `iris-data` volume at `/data`, the
`healthcheck`, and the same `serve` command. `deploy/compose.yaml` is the build configuration for `make image` and for
hosts that build their own image ([below](#building-on-the-host)). The public hub does not run from
it. Below, `<host-compose>` stands for the host's file.

Leave `cpu_shares` out of `<host-compose>`, so that the container keeps the default weight. The hub needs
little of the CPU, but every session waits for its answers, and with a lower weight it gets less CPU time
whenever other work wants the same cores. A file that still has `cpu_shares: 512` from an earlier version
of `deploy/compose.yaml` applies it again each time the container is created.

To deploy release `<tag>`, in one shell on the hub's machine:

1. Pull and verify the image as described in
   [Pulling and verifying a release image](#pulling-and-verifying-a-release-image). Record the index
   digest, compare it with the output of the release run's image job, and run both
   `cosign verify` and `gh attestation verify` with that tag's identities. Use the image only if
   both pass. Then fix the names the later steps use:

   ```sh
   tag='<tag>'
   IMAGE='ghcr.io/mateusz-klatt/iris@sha256:<index-digest>'
   commit=$(gh api "repos/mateusz-klatt/iris/commits/$tag" --jq .sha)
   version="${tag#v} (commit $commit; source clean; console unverified)"
   test "$(docker run --rm "$IMAGE" version)" = "$version"
   ```

2. Record what is running now, for a rollback:

   ```sh
   previous=$(docker inspect --format '{{.Config.Image}}' iris)
   previous_version=$(docker exec iris /iris version)
   ```

3. Back up the database and service files to an owner-only directory off the volume. Match `db`
   (`--db`), `owner` (`--token-file`), `key` (`--console-key-file`, default `<db>.console.key`) and
   `marker` (`--host-token-marker`, default `host-tokens` beside the active owner file, which may
   have moved during
   [host-token cutover](host-token-cutover.md#3-separate-the-hub-owner-file-from-the-local-client))
   to the running container's arguments and state. Set `key` or `marker` to an empty string only
   after confirming that file is absent. Stop the deployment if the backup block fails.

   ```sh
   backup="before-${tag:?}-$(date -u +%Y%m%dT%H%M%SZ).db" && (
     set -eu
     umask 077
     backup="$backup"
     db=/data/iris.db
     owner=/data/hub.token
     key=/data/iris.db.console.key # set to "" only after confirming no console key exists
     marker=/data/host-tokens      # set to "" only after confirming no marker exists
     backup_dir="/path/to/private-backups/${backup%.db}"
     mkdir -m 700 "$backup_dir"
     docker exec iris /iris admin backup "$db" "/data/$backup"
     docker cp "iris:/data/$backup" "$backup_dir/$backup"
     docker cp "iris:$owner" "$backup_dir/owner.token"
     if [ -n "$key" ]; then
       docker cp "iris:$key" "$backup_dir/console.key"
     else
       echo "skipped console.key (deployment has none)"
     fi
     if [ -n "$marker" ]; then
       docker cp "iris:$marker" "$backup_dir/host-tokens"
     else
       echo "skipped host-tokens (deployment has none)"
     fi
     chmod 600 "$backup_dir"/*
   )
   ```

   If the volume is lost, keep the archived owner token and marker with the recovered service.
   A rollback on the same hub uses its current owner token and marker. A compatibility backup
   restored without the marker or `--require-host-tokens` starts in compatibility mode. If `--db`
   and `--token-file` share a directory symlink or junction that may be retargeted to a backup,
   give `--host-token-marker` a path outside it.

4. Change the pinned digest in `<host-compose>` to the digest of `$IMAGE`, then replace the
   container. `--no-build` and `--pull never` prevent Docker Compose from building or pulling an
   image, so the command fails if the configured image is not available locally. Step 1 already
   pulled the verified image.

   If the release brings a migration and the hub enforces host-bound tokens, first stop the hub and take
   a [plain copy](#going-back-with-a-plain-copy) of its database. Only that way back keeps the tokens
   of the computers. A database that holds notes [doesn't have it](#backups-with-notes).

   ```sh
   docker compose -f <host-compose> up -d --no-build --pull never iris
   ```

5. Install the command-line `iris` for this machine from the same release. Take it out of the image,
   where it is at `/iris`. The image packages the binary from the release archive, so this is the
   released binary:

   ```sh
   work=$(mktemp -d)
   docker create --name iris-cli-extract "$IMAGE"
   docker cp iris-cli-extract:/iris "$work/iris"
   docker rm iris-cli-extract
   install -m 755 "$work/iris" "$HOME/.local/bin/iris"
   ```

6. Check container health and verify readiness by hand, then record what was deployed. The image
   and `deploy/compose.yaml` run `/iris healthcheck --url http://127.0.0.1:7878/v1/status` (with
   a 150-second `start_period` for migrations and the 120-second recovery window, where `/v1/status`
   returns `{"status":"ok"}` once listening); keep the manual `/v1/status` check as post-deploy
   verification, and repeat the restart check after a minute, because a crash loop shows only as
   a rising count:

   ```sh
   curl -fsS --retry 30 --retry-connrefused --retry-delay 1 http://127.0.0.1:7878/v1/status
   test "$(docker inspect --format '{{.State.Status}} {{.RestartCount}}' iris)" = "running 0"
   docker inspect --format '{{.State.Health.Status}}' iris
   test "$(docker exec iris /iris version)" = "$version"
   test "$(iris version)" = "$version"
   printf '%s tag=%s commit=%s image=%s previous=%s backup=%s\n' "$(date -u +%FT%TZ)" "$tag" "$commit" "$IMAGE" "$previous" "$backup" >> "$HOME/iris-deploys.log"
   ```

   The record names the image by its registry digest, so it identifies exactly what runs. Cosign
   and the attestation tie that digest to the release workflow's run for the tag.

**First upgrade to schema `53`.** Plan one brief outage during migration. In the
[production-copy rehearsal](adr/048-hidden-mail-signals.md#production-copy-rehearsal), a 367 MB
database on a busy host took 18 to 24 seconds to answer. The background index build took
roughly a minute after startup. During that build, writes took longer, individual shell
hooks could reach their deadline, and member searches whose indexes were still building
returned `unavailable` (HTTP 503 in the console). The database grew from 367 MB to 450 MB,
with a further 45 MB in the WAL until checkpoint.

To roll back, first decide whether the previous image may serve the public address. That depends on
the console. Until a first cutover to named accounts has succeeded, going back to the previous image
restores the browser authentication used before the cutover. Once a cutover has succeeded, verify
that the previous image retains named authentication. For an older backend, first close public
browser/login/UI API access using the
[Apache rollback boundary](console-activation.md#rollback-while-preserving-the-browser-boundary),
preserving agent routes and authenticated doctor PUT. Do this before the old backend starts; a
binary or database rollback alone can restore legacy browser authority. The current host requires
the owner's password for Apache `sudo`; only the owner can install/reload the live filter and drain
existing browser connections. Agents can prepare and rehearse it. While the owner is unavailable,
keep a supported named-authentication image, or stop/move the hub off the proxied port; the latter
makes agent coordination unavailable too. Do not start an exposed old backend.

When rolling back to v1.10.1 from a release that registers Antigravity subagents, stop affected
`agy` sessions and their Iris helpers before switching the hub or clients. Restore the previous
hub and client binaries, then start fresh Agy processes and conversations after the old hub is
ready. A retained linked child can cause v1.10.1 to refuse warm reattachment of its root even
when the migration files match.

Before starting the previous image, check whether the migrations match and whether the previous
hub can safely use the live state left by the upgrade. If the deployment enforces host-bound
tokens, use an image that supports enforcement. Keep the enforced service setting and deployment
marker. An older hub binary has no general startup schema-version fence. For example, a
`v0.1.18` hub opens a schema-33 database silently and lacks retired-tombstone filtering.
New mailbox inserts fail because its positional 7-value `INSERT INTO Agent` rejects the
10-column table. For different migrations, the primary rollback path is to stop the hub
and restore the compatible pre-deploy backup or plain copy. A healthy schema-`53` database
has the [exception below](#migration-053-rollback-exception) for the exact rehearsed pair.
Restoring a backup loses mail and state written after it was taken, so first back up the
current database to a separate private place. If you took a
[plain copy](#going-back-with-a-plain-copy) for the upgrade, use it to keep the computers'
tokens valid.

Take the commit from `$previous_version` and compare the migration files directly.
`git diff --quiet "<previous commit>" "$commit" -- internal/store/migrations`.

- **Exit status 0:** the two releases ship identical migrations. If the previous image also meets
  the live-state and enforcement conditions above, reuse the live database. Writes made since
  the upgrade remain subject to normal startup recovery and retention. A direct upgrade from
  v0.1.13 to v0.1.14 is one example of matching migrations. Both stop at schema 28.
- **Exit status 1:** the migrations differ. Restore the pre-deploy backup or plain copy by
  default. The [migration 053 rollback exception](#migration-053-rollback-exception)
  states the conditions for reusing a healthy schema-`53` database with `v1.9.4`.

When reusing the live database, put `$previous` back as the pinned image in
`<host-compose>`, and replace the container the same way. Install the command-line `iris`
from that image with step 5, using `$previous` in place of `$IMAGE`:

```sh
docker compose -f <host-compose> up -d --no-build --pull never iris
```

Once the previous image is running, reload every console tab, including one that was already open.
Reloading loads the console from the image that is now running.
- **The current console's read route:** it acknowledges a thread with `POST /v1/ui/threads/{id}/read/{message_id}`. A v0.1.13 hub does not have that route, and answers `not_found` before it acknowledges anything.
- **The older route:** v0.1.13's `POST /v1/ui/threads/{id}/read` acknowledges the whole thread and ignores `last_message_id`. An open current tab never sends it.
- **A snapshot without a watermark:** when the thread snapshot has no `high_water_message_id`, the tab sends nothing and tells the operator to reload.

The host keeps pulled images until they are removed. Keep the one running and the two before it.
GHCR keeps the release images, so a removed one can be pulled again by digest and verified as in
step 1.

Do not use `git log` over that range for the migration check: it also lists a migration that was added and
later reverted within the range, as ADR 037's 029 and 030 were before v0.1.14, although the release
trees are identical. An older hub can open a newer database and fail later during use.
When the exact pair falls outside a documented exception, stop the hub and restore the
compatible copy from before the upgrade. Migration 024 drops the account and assignment
import ledgers. A pre-024 binary
can open a version-24 database because the store has no maximum-version fence;
it fails only where it touches a dropped table. Use the matching pre-deploy
backup for that rollback. The procedure cannot enforce the choice made by the
hub OS owner.

Migration 025 only adds the restore marker's table. v0.1.2 ignores that table, so going back to
v0.1.2's image alone after deploying migration 025 is safe. That was checked for v0.1.2 only, and a
binary from before migration 024 is not safe on such a database in any case. The pre-deploy
backup in step 3 is made by the hub that is running, so a hub from before migration 025, as v0.1.2
is, writes no restore marker into it. Restoring it keeps the stream unless the database it copied
already carried a marker, or you mark the copy with `iris admin mark-restored` before it goes into
place ([Retention and restore](#retention-and-restore-adr-006)). A hub from before migration 025
ignores the marker, so after a rollback to one the stream changes only at the next start of a
binary with that migration.

Migration 051 ([ADR 048](adr/048-hidden-mail-signals.md#2-event-numbers-for-each-agent-built-migration-051)
slice 2) adds `Agent.event_seq`, `Agent.pruned_through`, `Event.agent_seq`, unique index
`event_agent_seq`, and `FeatureEpoch('event_numbers')`, leaving `Meta`, `Cursor`, and the
`delivery_attention_seq` trigger unchanged. It was verified under `make compat` against `v1.0.0`:
the older hub continues writing `NULL` `agent_seq` rows, populates `Delivery.attention_seq` via
the trigger, prunes and sweeps cleanly, and on return to schema `51` `Open` detects the
`Meta.boot_epoch` / `FeatureEpoch` mismatch and repairs rows and counters before serving. Because
each agent now carries a derived UUIDv8 stream ID, clients see one stream reset and
re-announcement of still-pending attention on upgrade and on each switch between an older and a
schema-`51` hub (already-acknowledged mail is not re-announced). As with every migration, keep the
pre-deploy backup from step 3 as the primary rollback path.

Migration 052 ([ADR 048](adr/048-hidden-mail-signals.md#4-one-table-says-which-repository-sees-which-message-built-migration-052))
adds `MessageScope` and `MessageArrival`. Database triggers maintain the repository visibility
and arrival order when v1.9.4 writes to the migrated database. The compatibility test exercises
migration, an older writer, and return to the new store on one scratch database, using the store
built from the pinned v1.9.4 tag. The image-only procedure below applies to a source
database at schema `53`.

#### Migration 053 rollback exception

Use image-only rollback to the verified, signed `v1.9.4` release image only when all of the
following hold.

- The source release's highest migration is `053`, and the healthy live database has exactly
  `PRAGMA user_version=53`.
- The release notes name the signed `v1.9.4` rollback image digest. The deployment record
  from step 6 names the digest of the newly deployed image. The switch and return passed on a
  disposable copy of the hub's own database.
- The deployment retains its pre-deploy backup, its required host-token setting and marker,
  and its browser access boundary.

In the [production-copy rehearsal](adr/048-hidden-mail-signals.md#production-copy-rehearsal),
the published `v1.9.4` image answered in 0.9 s on schema `53`, accepted a message and passed
SQLite `quick_check`. Returning to the new hub rebuilt the repository search indexes and
found that message. The rehearsal also restored the schema-`51` copy separately.

Use the pre-deploy backup or compatible plain copy if the live database is damaged, the
rehearsal fails, the image pair differs, or the database or source release falls outside
the stated schema bounds. Preserve a private backup of the current database before replacing it.

What this cannot do:

- The checks tie the digest to the release workflow's run for the tag. They do not show that the
  source was reviewed, or that the code is safe. Anyone who can push a `v*` tag or change the
  workflow decides what is built.
- Docker does not enforce the verification. Nothing stops a compose file from naming an
  unverified digest. These steps are a procedure, not a gate.
- `<host-compose>` lies outside the repository, so no review and no CI sees a change to it. Nothing
  detects drift between it and `deploy/compose.yaml`.
- The version check catches the wrong image, not a dishonest build.
- Step 4 is the first time a new release image serves, unless it was rehearsed first on a scratch
  database, as the first cutover to named accounts requires.
- An open console tab keeps the script it already loaded. Rolling the image back does not drop
  that script. Until the operator reloads, that tab does not mark threads read against a v0.1.13
  hub. After the reload, the previous console acknowledges a thread the way that hub does.

### Deploying a main commit between releases

Between releases, a commit on `main` can be deployed from the image CI built for it. This path has
no signature, no attestation and no registry digest. What ties the image to its source is GitHub's
record of the CI run.

On every push to `main`, a CI job of its own builds the image with `make image` from a checkout no
other step has touched, checks that it names that commit with a clean source, and keeps it for 7
days as a workflow artifact named `iris-image-<full commit>`. The artifact holds
`iris-image.tar.gz`, from `docker save`, and `iris-image.txt`, which records the commit, the
platform, the runner's image ID and the layer list. The image is linux/amd64, which is what the
hub's machine runs.

A pull request's run keeps an image too, for one day, as
`iris-rehearsal-image-pr<number>-<head commit>`. It is built from the merge of the pull request's
head into `main` and names that merge commit, which exists nowhere else. It is there to rehearse a
change before it is merged, on a loopback address with a scratch database. It is never deployed:
the procedure below takes only `iris-image-<commit>` from a run of a push to `main`.

To deploy commit `<commit>` of `main`, in one shell on the hub's machine:

1. Select the successful run of a push to `main` for exactly that commit, and download its image:

   ```sh
   commit=$(gh api "repos/mateusz-klatt/iris/commits/<commit>" --jq .sha)
   run=$(gh run list --repo mateusz-klatt/iris --workflow ci.yml --branch main --event push --commit "$commit" --status success --limit 1 --json databaseId --jq '.[0].databaseId')
   test -n "$run"
   attempt=$(gh api "repos/mateusz-klatt/iris/actions/runs/$run" --jq .run_attempt)
   artifact=$(gh api "repos/mateusz-klatt/iris/actions/runs/$run/artifacts" --jq "[.artifacts[] | select(.name == \"iris-image-$commit\")] | max_by(.created_at) | .id")
   work=$(mktemp -d)
   gh run download "$run" --repo mateusz-klatt/iris --name "iris-image-$commit" --dir "$work"
   archive=$(sha256sum "$work/iris-image.tar.gz" | cut -d' ' -f1)
   grep -qx "commit=$commit" "$work/iris-image.txt"
   grep -qx "platform=linux/amd64" "$work/iris-image.txt"
   ```

2. Load the image, tag it with its full commit, and compare it. Loading moves the
   `iris-iris:latest` tag, which `<host-compose>` does not name, so nothing that is running changes:

   ```sh
   docker load -i "$work/iris-image.tar.gz"
   IMAGE="iris-iris:$commit"
   docker tag iris-iris:latest "$IMAGE"
   test "$(docker image inspect --format '{{json .RootFS.Layers}}' "$IMAGE")" = "$(sed -n 's/^layers=//p' "$work/iris-image.txt")"
   version="dev (commit $commit; source clean; console unverified)"
   test "$(docker run --rm "$IMAGE" version)" = "$version"
   image=$(docker image inspect --format '{{.Id}}' "$IMAGE")
   ```

   The comparison uses the layer list because an image ID depends on how a Docker daemon stores
   images: the runner uses containerd's image store, and a daemon on overlay2 may report a different
   ID for the same image.

3. Record what is running and back up, as in steps 2 and 3 of the release procedure, with `$commit`
   in place of `$tag` in the backup's name.

4. Set the service's image in `<host-compose>` to `iris-iris:<full commit>`, the value of `$IMAGE`,
   then replace the container:

   ```sh
   docker compose -f <host-compose> up -d --no-build --pull never iris
   ```

5. Install the command-line `iris` from the same image with step 5 of the release procedure.
   `$IMAGE` names the loaded image, so the commands are unchanged.

6. Run the four checks of step 6 of the release procedure. Then record what was deployed with this
   line in place of that step's record:

   ```sh
   printf '%s commit=%s run=%s attempt=%s artifact=%s archive_sha256=%s image_id=%s previous=%s backup=%s\n' "$(date -u +%FT%TZ)" "$commit" "$run" "$attempt" "$artifact" "$archive" "$image" "$previous" "$backup" >> "$HOME/iris-deploys.log"
   ```

   These values answer different questions. The run and attempt name the CI execution, the
   artifact ID names GitHub's stored copy, the checksum identifies the downloaded archive, and the
   image ID identifies the loaded image on this host. None of them is a registry digest: `docker
   save` and `docker load` produce none.

To roll back, follow the release procedure's rollback, including its console and migration checks.
`$previous` is whatever `<host-compose>` named before: a release digest, or an `iris-iris:<commit>`
tag. A CI image cannot be pulled again, and its artifact expires after 7 days, so the copy on the
host is the rollback. Keep the image that runs and the two before it, and remove older CI images
with `docker image rm iris-iris:<commit>`.

What this path cannot do, beyond the limits listed for a release:

- Nothing signs or attests the image, and it has no registry digest. It is tied to the source only
  by GitHub's record of the CI run of that commit. Anyone who can push to `main` or change the
  workflow decides what CI builds.
- The version string is an assertion made by the build. The checks catch the wrong file, not a
  dishonest build.
- CI runs only `iris version` from this image. Its run as non-root on a fresh volume uses the
  release image, so step 4 is the first time this image serves, unless it was rehearsed first on a
  scratch database.
- After 7 days the artifact can no longer be downloaded, so step 1 fails for that commit. An image
  already loaded on the host can still serve a deployment or a rollback.

### Building on the host

Another deployment without that constraint can build from the repository root:

```sh
make image
docker compose -f deploy/compose.yaml up -d
```

`make image` reads the commit before Docker collects the build context, so a checkout that something
else can change may stamp a commit other than the one built. CI's checkout is exclusive, so the race
does not arise there.

Both ways start the sole container named `iris`, with restart unless-stopped.
`make image` stamps the full commit and source checkout's dirty state before building the console;
`VERSION` optionally names the build. Direct Docker builds must pass `COMMIT` and `MODIFIED`
(`true`, `false`, or `unknown`) as build arguments. The context excludes `.git`, so the image
cannot discover that identity by itself. `iris version` inside the container and authenticated
hub status report the same identity; unauthenticated status remains only `{"status":"ok"}`.
A new hub starts without enforcing host-bound tokens. On a hub that several machines share, switch
enforcement on with the [host-token cutover](host-token-cutover.md).
The hub creates /data/hub.token once. Retrieve it through an administrator-controlled
channel and distribute it privately; do not paste it into chat, URLs or shell history.
Setup cannot fetch or provision this credential. Back up the database with
`iris admin backup` (below) or while the hub is stopped; copying only a live .db can omit WAL data.

### Retention and restore (ADR 006)

The hub sweeps at start and then hourly. It drops events after 7 days, idempotency records after a
day of its own running time ([ADR 047](adr/047-retry-clock.md)), claims and waits that were over 30
days ago, and terminal Executions last seen more than 30 days ago when no retained record needs
them. It retires a client Agent at least 30 days after its newest Execution entered `ended`, once it
has no active or recovering Execution, no unacknowledged incoming delivery, and no live claim. Lost
and offline Agents start no clock, except in a silent repository. A retired mailbox stops accepting
new mail. It remains in retained history with its original name followed by `(retired)` until its
references and retry dependencies are gone. The human inbox remains available.

A silent repository goes with all its mailboxes once it has shown no sign of life for 30 days. Silent
means that it holds no mail, that nobody has worked, claimed or waited there in that time, that it has no
person's mailbox, and that nobody has set it up: no console account has been given access to it, and its
contact, case policy and claim settings are the defaults. It makes no difference whether its last session
ended or was lost. While something still names a part of it, it waits for a later sweep. A session that
comes back later makes the repository again, with a new id, and a merge by `iris admin merge` has to be
repeated then. [Handoffs](#notes) are no sign of life and go with the repository. After a restore a repository whose
handoffs are still closed waits. One without handoffs doesn't.

Other repositories qualify for removal after 30 continuous days with no client or human mailbox and no
retained mail, including cross-repository mail. A tombstone alone does not restart the clock. Any
remaining Agent row or other dependency defers deletion. Removing the repository removes its
aliases and grants, and revokes affected console sessions. Later discovery can assign a new id.
`iris serve` logs the counts of Agent retirements and repository removals with the other sweep
counts, including zero at startup. The sweep cannot tell a probe from a real checkout, establish
that a client process exited, bound mail storage, or erase copies in backups. It changes hub records
without changing client processes or checkout files. Claims remain advisory outside mediated actions.

To take a backup while a native hub runs, match `db`, `owner`, `key` and `marker` to the running
service as in [the container backup step](#deploying-the-public-hub-from-a-release-image), setting
`key` or `marker` to an empty string only after confirming that file is absent, and point
`backup_dir` at a new directory in private storage. Stop if the block fails.

```sh
(
  set -eu
  umask 077
  db=/path/to/iris.db
  owner=/path/to/owner.token
  key=/path/to/iris.db.console.key # set to "" only after confirming no console key exists
  marker=/path/to/host-tokens      # set to "" only after confirming no marker exists
  backup_dir="/path/to/private-backups/iris-$(date -u +%Y%m%dT%H%M%SZ)"
  mkdir -m 700 "$backup_dir"
  iris admin backup "$db" "$backup_dir/iris.db"
  install -m 600 "$owner" "$backup_dir/owner.token"
  if [ -n "$key" ]; then
    install -m 600 "$key" "$backup_dir/console.key"
  else
    echo "skipped console.key (deployment has none)"
  fi
  if [ -n "$marker" ]; then
    install -m 600 "$marker" "$backup_dir/host-tokens"
  else
    echo "skipped host-tokens (deployment has none)"
  fi
)
```

`iris admin backup` captures only the database. The copy keeps SQLite's temporary storage in
memory. It reads the database read-only,
in one read transaction (SQLite's
`VACUUM INTO`), so the copy is one moment of the live database with its WAL applied. It creates a
new owner-only `<name>.partial` directory beside the destination (`0700` on Unix or a protected
owner-only ACL on Windows) and writes an empty owner-only copy inside it before SQLite fills it.
It sets the restore marker in the copy (below), runs SQLite's integrity check on it, links it into
place, and removes its temporary files and directory. It refuses a destination or `.partial` path
that exists, the live database among them, and never replaces a file that appears meanwhile. A
failed backup leaves nothing behind. It prints the schema version, the counts of messages and
events, that the restore marker is set, and the restore-check command for the new file. Keep the
separately copied owner token, console key and enforcement marker in private storage.

To test a restore, never use the live volume. Copy a backup out of the archive, then run:

```sh
iris admin restore-check /path/to/backup-copy.db /path/to/empty-scratch-dir
```

Use a standalone backup file and keep it stable throughout the check. The command refuses a
non-empty or non-regular `-wal` or `-journal` beside the supplied path or its target after
following symlinks or Windows junctions.
If a sidecar contains data, keep the files together and use `iris admin backup` on a healthy
source to create a standalone backup. Use an independent file for the check. A hard link to a
live database shares its main file while leaving the WAL or journal beside the original name,
where the check cannot find it from the hard link.

The command copies the backup into an empty or new scratch directory. It must be able to list
an existing directory and refuses to overwrite a `hub.db` another process has created there. It
runs SQLite's `PRAGMA integrity_check` on the scratch copy with `query_only` enabled before
the rehearsal writes to the copy. If the check passes, it opens the copy in a throwaway hub on
a loopback port with a token of its own. It then checks:

- that every session active at backup time is recovering, none live. Sessions whose recovery window
  had already passed are counted on a line of their own and do not fail the check;
- that the restored hub answers status;
- that a session presenting a generation the backup never saw receives a typed `409 lost`
  with the expected `highest_generation`;
- that a synthetic, terminal generation 1 refuses a generation-zero retry with floor 3
  and leaves no generation 2;
- that a monitor whose cursor is ahead of the restored history gets a reset;
- for a backup with a restore marker, that the restored hub runs on a new stream. A backup without
  one gets a warning instead of this check, which names `iris admin mark-restored` (below);
- for a backup that can hold [notes](#notes), from schema 55 on, that the numbers of notes and versions are the
  same, that every scope is closed with sharing off, and that all creation generations are new. It sends no
  requests for notes. The command refuses such a backup without a restore marker before it creates anything in
  the scratch directory, also if it holds no note and notes are off;
- that the same backup is still readable, matches the bytes copied, and passes the sidecar check again.

Before that rehearsal, it reports whether the destination would start this copy under its host-token
policy (ADR 040). Name the destination's policy with `--require-host-tokens`, or with
`--host-token-marker PATH` for the deployment marker that `iris serve` reads. Otherwise the
snapshot's saved policy applies.
- For an enforced destination, any active copied credential is a `FAIL`:
  - an unbound one, or any one in a marked copy, would stop startup;
  - a bound one in an unmarked copy would come back to life.
- On an enforced restore, run the check on the copy you prepared with
  `iris admin mark-restored --require-host-tokens`, and pass the destination's flag or marker. A
  clean run is the gate for the cutover.
- The check knows only the policy you name and the snapshot's own. Pass the destination's real
  setting. The check does not inspect the destination's service, or whether its marker is
  published there.

An enforced rehearsal revokes the copied credentials in scratch, then starts an enforced hub. Its
own owner bearer only reads status, and the check confirms that the hub refuses that bearer for a
session. The probes use scratch bearers bound to the exact host each one presents: `restore-check`,
and the host of a sampled session, which must be a host ID that can be enrolled.

It also runs the regular retention sweep on scratch and prints how many Agents it retires and
repositories it removes, including zero. The check changes only scratch. A pre-migration backup
has no recorded Agent end time. Migration 033 starts a full 30-day clock at its first observation
of each already ended Agent, so the immediate scratch sweep can retire zero. A pre-sweep backup
can contain records since removed from the live database. A restore may bring them back and a
later sweep may remove them again once the restored evidence qualifies. A restore cannot replay
later deletions or recover writes made after the snapshot.

Before the first rollout, rehearse on a copy of the pre-deploy backup and keep the original. To
roll back across migration 033 to `v0.1.18`, which predates host-token enforcement and so cannot
serve an enforced deployment, stop the hub and restore the compatible pre-deploy
backup before starting the older binary: `v0.1.18` has no startup version fence, so it would open
schema 33 silently, then fail on new `Agent` inserts (positional 7-value insert against the
10-column table) and omit tombstone filtering on reads and sends. Replacing the binary cannot undo
a committed sweep, and restoring the pre-deploy backup loses all mail and other writes committed
after that backup.

A failed run exits non-zero. A failed rehearsal check prints `FAIL`. Before a real restore, stop
the hub and follow [console isolation, fresh-key activation and grant
review](console-activation.md#restore-a-database-with-browser-access-isolated). That procedure
checks named browser authentication. With the hub still stopped, do the following.

1. Back up the current database with `iris admin backup` to a separate private place. Keep that
   backup because it holds the writes made since the older backup.
   - If verified database damage prevents that backup from succeeding, keep the hub stopped.
     Copy the current `iris.db` and each existing `iris.db-wal`, `iris.db-shm`, and
     `iris.db-journal` to a separate private directory before replacing anything. Verify that
     all copies succeeded and keep them together for diagnosis and possible recovery.
   - For any other failure, stop the restore until `iris admin backup` succeeds.
2. Prepare a copy of the reviewed backup as described below, and require `restore-check` to pass on
   it, with the binary of the version that will run and the destination's host-token policy.
3. Copy the checked file over `iris.db`. Remove any old `-wal`, `-shm`, or `-journal` from the
   active database directory after preserving the files required in step 1. In a container, the
   file must belong to the service's UID and GID (by default `65532:65532`) with mode `0600`, or
   the hub cannot open it. The Iris image has no shell. Use a helper image as in
   [step 6 of the host-token cutover](host-token-cutover.md#6-stop-rotate-and-start-with-enforcement).

Never move the backup file itself into place: the first start consumes the restore marker of the
file it runs on, and the archive should keep a marked copy. If restore-check warned that the backup has no
restore marker, mark the copy on the host before it goes into place, while no hub has it open:

```sh
iris admin mark-restored /path/to/backup-copy.db
```

When the destination enforces host-bound tokens, always prepare the copy with
`iris admin mark-restored --require-host-tokens` instead, even if it already has a restore marker. Run it
with the binary of the version that will open the copy, because it migrates the copy to that
binary's schema. Start with the destination's current owner token and enforcement marker, and enroll
new host tokens. The plain command leaves the copied tokens as they were, and an enforced hub
refuses to start on a marked copy that holds an active host token.

Without that flag, the command sets the marker and changes nothing else in the file.
It refuses a file that is not a hub database, and a database that a hub has open under that path or
a link to it; it cannot see a hub that opened the file through a hard link or another mount. It writes the marker into the database
file itself before it reports success. If another process keeps the copy open in a way that stops
that, it fails and says so; close that process and run it again. Keep the old console key
withheld. Agents reattach with eligible proof or use the
[restore floor recovery procedure](adr/006-retention-and-restore.md#addendum-of-2026-11-22-the-restore-generation-floor).
Reopen browser access only after the named-console recovery checks pass.

Deploy the restore floor in one release, hub first. Upgraded hooks fail closed for the
generation-zero retry when an older hub omits `highest_generation`. The edit still gets a
normal allow, and `iris doctor` reports “hub predates restore floor” from the hook observation.

The restore marker (ADR 006, amended on 2026-11-13). The first start of a hub with migration 025 on
a copy that carries it runs on a new stream, removes the marker from that copy, and says so on
standard error. The clients then tell or wake for what is pending once more: the hooks and the wake
runner for mail and freed paths, a monitor for mail only. A database without the marker keeps its
stream, unless `iris admin mark-restored` marks it before its first start. Only `iris admin backup`
from migration 025 on writes the marker by itself. A copy of the live file, a
volume snapshot, or a backup made by an older binary carries one only if its source did, so it is
normally unmarked; that includes the pre-deploy backup taken before the first release with that
migration. On such a database, mail sent after the restore whose event is at or below a cursor a
client remembers may be announced by no hook or monitor and wake no one until newer attention
arrives. A monitor that reconnects while its cursor is still ahead of the restored history gets a
reset and catches up. The counts and the inbox show the mail in every case.

### Going back with a plain copy

On a hub that enforces host-bound tokens, a restored `iris admin backup` ends all of them, so every
computer needs a new one, and the assistants have to be connected again. Right after an upgrade with a
migration there is a way back on the same hub that avoids this: a plain copy of the database, taken
while the hub is stopped for the upgrade. Don't use it for a database that
[holds notes](#backups-with-notes).

Before the upgrade:

1. Make the backup of [step 3](#deploying-the-public-hub-from-a-release-image) and run its restore check
   while the old hub still runs. The plain copy doesn't replace it.
2. Stop the hub. A clean stop writes everything into `iris.db`. If an `iris.db-wal` is left that isn't
   empty, the copy would not be whole: start the old hub again and look for the reason.
3. Copy `iris.db` to a private place, and check the copy with `PRAGMA quick_check`. From schema 55 on that needs
   SQLite 3.37 or newer, because the tables for notes are strict.
4. Start the new image.

To go back:

1. Stop the hub, and back up the current database with `iris admin backup`. After a crash the last
   changes can be only in `iris.db-wal`, and a copy of `iris.db` alone would miss them.
2. Compare that backup with the plain copy for access that ended in between. The list below says what
   to look for.
3. Copy the plain copy over `iris.db`, remove the old `-wal` and `-shm` files, and set the owner and
   mode as for a [restore](#retention-and-restore-adr-006). Nothing else from there applies:
   `restore-check` fails on this copy, because its tokens still work. Don't run `mark-restored` on it.
   The hub would refuse to start, or with `--require-host-tokens` every token would end.
4. If step 2 found something, close the public address first. Then start the previous image, end that
   access again, and open the address.

What this way cannot do:

- What was written after the copy is lost, as with every restore.
- **Access that ended since the copy comes back:** revoked tokens, removed assistants, disabled
  accounts, roles and repository permissions that were taken away, old passwords and signed-out
  sessions. That is why it is only for the time right after an upgrade.
  [ADR 040](adr/040-host-bound-tokens.md) asks for a marked restore for this reason. This way is the
  one exception.
- An assistant that renewed its access since the copy has to be connected again.
- The copy has no restore marker, so the hub keeps its stream. New mail can then stay unannounced
  until newer mail arrives. The inbox and the counts show it.
- Iris can start the previous image on the upgraded database. When the migrations differ,
  use the compatible copy unless the
  [migration 053 rollback exception](#migration-053-rollback-exception) applies.

### Git remote credentials

Iris clients remove userinfo from Git remotes before sending them. SSH URLs keep the login name
and lose a password, and scp-style login names such as `git@host:path` stay. Local paths and file
URLs stay as they are, also with an `@`. A remote whose credentials cannot be told from its
address, such as one with an unescaped `#` in the password, is treated as absent. The hub applies the same rules
to older clients' requests, including grouped claims.

Four more kinds of remote are treated as absent:

- An `ext::` address. It is a command, and any of its arguments can be a secret.
- An address with another URL inside it and an `@` after that URL's `://`, also when these characters
  are percent-encoded. Examples are a mirror's address in front of the real one, a remote helper whose
  name has a `.`, `+` or `_`, and a comment after the URL in the Git configuration, because Iris
  reads the whole line. Iris also reads these characters when the `%` is encoded again (`%253A`), but
  not when a digit is encoded (`%25%33A`).
- An HTTP or FTP address with three slashes and an `@`, such as `https:///user:password@host/repo.git`.
  Git skips the third slash and logs in. With another scheme, such as `file:///`, the address stays.
- `host:repo@old.git`, because it reads like `user:password@host`. Write `git@host:repo@old.git` or
  `ssh://host/repo@old.git`, and it counts.

Iris finds the repository of a checkout without a remote by its folder and its Git directory on that
host. A second clone is another repository to Iris.

Iris recognises a credential only where an address has one. A secret in another place stays, for example
in a path, in a query such as `?token=`, or in a comment without a URL.

On startup the hub cleans checkout aliases, recorded worktree remotes, repository
names and names in cached grouped-claim refusals in one transaction. It removes a shared
`remote:` alias whose own text shows that an older version made it from a remote that is now absent. One
that reads like an ordinary address stays, for example `forge.example/team/repo` from
`ext::helper git@forge.example:team/repo`. Then the old checkout alias, which names that address, no
longer matches either. If Iris also can't tell the checkout by its folder, it can get a new repository.

A name with an `@` stays when the repository's own recorded folders or credential-free remote paths
are evidence for it. For unexplained names, including custom and historical names, startup keeps only the part
after the last `@` because a name from a pathless URL could have included a credential.
A checkout of a private remote that its client registered without a worktree ID leaves no such
evidence, so its name can be shortened too. Only the displayed name changes. A name without an
`@` stays, also when an older version took it from an `ext::` command. Such a name can contain the
secret itself, and the console and refusals show it. So if a checkout ever had an `ext::` remote with
a secret, change that secret.
Startup updates a cached refusal only when the text uses the former name of a repository
renamed during that start, in a wording that this version recognises. Any other refusal stays until
the retention sweep drops its idempotency record, after a day of the hub's running time.
Startup cannot reconstruct a name that an earlier cleanup already truncated.

Alias collisions within a repository coalesce. Collisions across repositories leave both
identities in place and use the normal ambiguity rules. Existing sessions recover their
repository and claims as usual.

The schema version and existing alias formats stay the same. An older image that
supports that schema can open the cleaned database, and a client that sends the cleaned
remote can look up the same checkout. An older client talking to a rolled-back hub can write
the raw remote again. If the old hub needs a literal alias to distinguish histories, the
raw spelling may fail to match it. In that case the guard reports ambiguity, and a fresh
registration can get an isolated repository. The hub can verify a pre-upgrade claim retry
digest when the old client still supplies the original spelling. A client that now sends
the cleaned spelling may need a fresh retry key for an operation recorded with credentials.
Before a rollback, remove credentials from the remotes of checkouts with older clients.

Startup cleans current database records. It cannot clean earlier backups, logs, exports,
Git configuration or other copies outside those records. It does not securely erase old
SQLite page or journal contents.

### Repairing a repository identity split (ADR 012)

History rewrites can leave one origin attached to historical roots and several
repository ids for the current root. Upgrading registration prevents further
unambiguous splits; it does not combine existing repositories. Only an operator
holding the hub's owner token can merge them. `iris admin forget` deletes mail and
history and must never be used as a substitute.

1. Identify the source and destination ids from the console's overview or the
   authenticated `GET /v1/ui/overview` response. Compare origin aliases, roots,
   hosts, agents and mail. The destination keeps its id, root, name and policies.
   Choose it deliberately; a common root alone also describes forks. The merge
   accepts explicitly selected differing roots, because that decision belongs to
   the operator. Merge one source at a time.

   A source that owns [handoffs](#notes) can't be merged, and the plan says how many
   it has. Read them in the console, record at the destination what is still
   needed, and delete them in the source. The merge is also refused while notes of
   either repository are still being deleted. It turns off what agents and
   assistants may do with the handoffs of the destination, also if the source had
   none. `handoff_sharing_stops` in the plan says whether that changes anything. An
   operator turns it on again in the console.

2. Take a new database backup using `iris admin backup` as above, and separately
   secure the owner token. Run `iris admin restore-check` on the backup with a new
   empty scratch directory. Require a passing check before proceeding. Keep this
   backup unchanged for rollback; rehearse using another copy.

3. In a private scratch directory, copy the backup to `rehearsal.db` and start the
   new binary on an unused loopback port, with a new scratch token:

   ```sh
   umask 077
   cp /path/to/backup.db /path/to/private-scratch/rehearsal.db
   IRIS_HUB_URL=http://127.0.0.1:17878 IRIS_TOKEN_FILE=/path/to/private-scratch/hub.token \
     iris serve --listen 127.0.0.1:17878 --db /path/to/private-scratch/rehearsal.db \
       --token-file /path/to/private-scratch/hub.token
   ```

   Keep this process in its own terminal. In another terminal, explicitly select
   that scratch hub and token, then plan and rehearse the merge:

   ```sh
   export IRIS_HUB_URL=http://127.0.0.1:17878
   export IRIS_TOKEN_FILE=/path/to/private-scratch/hub.token
   iris admin merge --from <source-id> --into <destination-id> --dry-run
   iris admin merge --from <source-id> --into <destination-id>
   ```

   Inspect the reported moved row counts, source and destination identities, alias
   spellings and coalescing, contact and mailbox slot changes. Verify mail and bindings in
   the copy after applying. The hub's ordinary restart recovery and retention
   apply to this copy; its running clients cannot reattach to a scratch token.

   A folder project, the record a hub before ADR 034 made for a session outside git, moves into
   its host's context with `iris admin merge --outside --from <folder-id> --into <context-id>`,
   rehearsed the same way. Its dry run lists the aliases, waits and shell baselines it drops.

   A repository that learned aliases from another checkout (ADR 032), such as a submodule's path
   or another project's remote, keeps them after a merge. List them in the copy and plan their
   removal with `iris admin unalias --repository <id> --dry-run -`, which reads the aliases one a
   line from standard input. Apply it in the copy and check that a new worktree registers in the
   repository it belongs to.

4. Resolve any refusal before the real run. Overlapping live claims between
   unrelated Executions refuse the entire operation, including case-folded and
   prefix overlaps. Ask the holders to finish or release, or deliberately revoke
   the claims through the console. Ended, expired or revoked claims remain history
   and move unchanged. Different case or conflict policies also refuse. Distinct
   nonempty repository contacts refuse: explicitly clear or choose a contact
   using `iris admin contact` first. A source-only contact transfers; an existing
   destination contact remains. These choices are never made by the merge.

5. On the operator's machine, explicitly set `IRIS_HUB_URL` to the intended hub, and
   name its owner token before the subcommand:
   `iris admin --owner-token-file OWNER-PATH merge ...`. Review a fresh dry run there,
   then run the same command without `--dry-run`. Each call uses one transaction; a refusal
   or storage failure rolls back every change. A dry run reserves nothing and
   does not expire leases. New claims or contact changes between calls can cause
   the real run to refuse safely.

6. Check that every host's peers and claims share the destination repository,
   bindings retain their Execution ids and generations, and historical mail is
   still accessible. The source id ceases to exist; update any saved repository
   ids. Existing Execution handles continue to work, and peer and claim reads with
   those handles use the current repository even when a client sends its cached
   source id. Updated clients refresh cached binding data through the existing
   bind route and consume heartbeat identity; `whoami` reports that response.
   Agent names and mailbox ids
   never change, even if two mailboxes have the same host/client/worktree slot:
   the source receives the first free slot and its mail stays separate. No mail
   is combined or acknowledged by the merge. Retried old operations still return
   their saved results, which can contain the retired repository id. Operator
   retries search the preserved operator mailbox namespaces before choosing the
   sender for new mail, so a lost response cannot cause a second send merely
   because the recipient moved. Exact saved retries explicitly naming a retired
   source id also work; fresh sends from that id are refused. Colliding keys with
   a unique exact request return that request's saved result. A changed request
   with no exact match, or multiple exact origins, gets `key_reused`; inspect
   history before deliberately choosing a new key.

Old MCP clients already send an Execution handle with peer and claim reads, so the
updated hub fixes their scope immediately. Their `whoami` still prints cached
identity because that client discards heartbeat data: upgrade or restart the MCP
process to refresh it. Updated clients also work with older bind responses and
lease-only heartbeat replies, but an older hub retains its server-side bugs.
Repository-only API requests have no Execution context and keep their explicitly
selected scope; update any retired ids in those integrations.

Rollback requires stopping the hub and restoring the complete pre-merge backup
using the restore procedure above. It also rolls back any later mail and other
writes, so stop clients and preserve a fresh backup before choosing that recovery.
There is no automatic inverse merge.
Do not roll back only the hub binary while keeping the merged database: older
code can lose operator retry continuity and select a nonexistent human mailbox.

Root discovery remains bounded to 128 loose first-parent commits. Packed or longer
histories report an unknown root; an unknown host cannot select among contradictory
remote histories. The operator merge can restore host-local continuity but cannot
infer the right history for a new host that supplies no root. Active registration
with a changed known root is refused rather than moving its claims implicitly;
repair the identities or end the session and register afresh after reviewing it.
Hooks still fail open on coordination failure, and neither hooks nor the guard
can enforce claims on edits they do not mediate.

Use `deploy/apache-iris.conf` as the complete HTTP and HTTPS vhosts, after enabling
ssl, headers, rewrite, proxy and proxy_http on Apache 2.4.47 or later. Provision the
certificate at /etc/letsencrypt/live/iris.klatt.ie/ first, with the ACME webroot at
/var/www/letsencrypt. The ACME path is served locally on both ports; all other HTTP
traffic redirects to the fixed HTTPS hostname. Keep a copy of the previous vhost.
Run `apachectl configtest` before reloading Apache. Adjust log directories for the
host distribution. Neither building this change nor its tests edits Apache.

Header choices are deliberate:

- `ProxyPreserveHost On` passes the public authority to Iris so its Host check and
  login-origin check see the intended hostname. `ProxyRequests Off` prevents this
  vhost from becoming a forward proxy.
- `ProxyAddHeaders Off` stops Apache from constructing a second forwarding chain.
  The `RequestHeader unset` lines discard client claims about source IP (`For`),
  authority (`Host`, `Server`, `Port`), transport (`Proto`, `Protocol`, `Ssl`) and
  rewritten paths (`Prefix`, `Uri`, `Path`); `Forwarded` removes the standard combined
  form. Header names are case-insensitive and duplicate values are removed too.
  Iris ignores all other forwarding fields. Do not introduce another forwarding
  consumer without extending this explicit removal list: mod_headers unsets literal
  header names, not wildcard names.
- `RequestHeader set X-Forwarded-Proto "https"` runs after removal and supplies
  Apache's own transport assertion. Only `--public-url` makes Iris trust that field,
  and then only from a loopback peer for the exact public Host. A matching header
  without that flag grants nothing. Do not expose the HTTP listener remotely.
- `Strict-Transport-Security` asks browsers to remember HTTPS for a year. It is sent
  even on errors, without imposing policy on other subdomains or requesting preload.
- `X-Content-Type-Options: nosniff` prevents MIME sniffing. Clearing the ordinary
  response table before setting the always table avoids duplicate values from Iris.
  Iris also sets its own CSP and no-store headers; preserve those through Cloudflare.

The two watch ProxyPass rules use upgrade=websocket and a 3600-second backend timeout
before the generic HTTP rule. Their distinct backend paths avoid worker sharing with
the catch-all. Iris sends protocol pings every 25 seconds, below the approximately
100-second Cloudflare idle cutoff, and closes a socket without a pong in 10 seconds.
A proxy or network restart can still disconnect clients; both CLI and console reconnect.
The custom access-log format omits query strings. Credentials and request bodies
must remain absent from Cloudflare and global logs too.

Apache directive details: [proxying and upgrades](https://httpd.apache.org/docs/2.4/mod/mod_proxy.html)
and [request/response headers](https://httpd.apache.org/docs/2.4/mod/mod_headers.html).

On each Linux, WSL or Windows client, run:

```sh
iris setup --hub https://iris.klatt.ie --clients claude
```

Omit --clients to integrate all detected clients, or give a comma-separated list.
Setup shows the exact configuration and token paths, saves client.json, skips the
local service for this remote HTTPS URL, and reports missing credentials honestly.
Place the privately obtained hub token at the displayed path with user-only access
(0600 on Unix or an owner-only DACL on Windows). Then use `iris doctor` to check
connectivity, authentication and the source of the URL. Open the configured hub's
URL in a browser. After explicit owner activation, sign in with a named account;
the public session cookie is Secure, HttpOnly and SameSite=Strict.

Every client command resolves environment, then client.json, then defaults. Discovery
looks beside IRIS_TOKEN_FILE if it is set, otherwise beside the platform's default
Iris hub.token (os.UserConfigDir/iris). The file contains `hub_url`, `token_file`, and optionally `session_succession` (default `false`)
and `host_id`; relative `token_file` paths are relative to `client.json`.

### Logical host IDs

`host_id` is this installation's logical host ID for host-bound tokens (ADR 040). Without it, the
clients use the operating system's host name. To enroll a host under another ID, or to keep an ID
across an OS rename, run `iris setup --host-id workstation` with your usual setup flags. Setup
shows the ID in its plan, says when it replaces a saved one, and writes it with the rest of
`client.json`. When the ID differs from the one the clients use now, the saved one or else the
operating system's host name, the plan also explains the cutover below. While interactive setup
waits for confirmation, another process may change `client.json`. Under the config lock, before
every write attempt, setup compares the whole file with the one it read for the plan. When the file
changed in any way, or was created or deleted, setup writes nothing and asks you to run it again.
`iris setup --yes` prints the plan, skips the confirmation and does not make this comparison. A later setup without `--host-id` keeps the saved ID. The value is exact and
case-sensitive, at most 255 bytes, with no whitespace, control character, `/`, `\` or `:`, and it
may not be `operator` or `unknown`; setup refuses any other value before it writes anything. Setup
cannot repair a `client.json` whose saved `host_id` is already invalid: correct or remove that
field by hand first. Before saving a different host ID, have a token bound to the new ID ready.
Have the owner issue it using the [cutover runbook](host-token-cutover.md#4-issue-and-install-one-token-per-installation).
Hooks pick up the saved ID on the next invocation. Running `iris mcp` and `iris watch` processes
switch IDs when they restart. Place the
matching token at the configured path during the cutover, restart those processes, and check the
host that `iris doctor` reports.

Before the change, read and handle the mail of the sessions on this host. Sessions under the new
ID are new sessions with new handles, and nothing moves mail or claims from the old ones. After
the change, start fresh client sessions. A client session that continues across the change, or
is resumed later, keeps its native session ID, so any local session proof it saved stays under the
same name and still holds a generation from the old ID. Its hooks send that generation under the
new ID. Unless the hub already has that session under the new ID at the same or a later generation,
for example after switching back to an earlier ID, it refuses the registration: the hook records
the refusal in the failure log and gives the session no Iris handle. Restarting `iris mcp` and
`iris watch` does not clear that proof. The refusal also depends on that proof: a resumed session whose
hooks never saved one sends no generation and registers under the new ID as a new session, with
none of the old session's mail or claims. Setup does not detect or end such sessions.

A local hub needs one more step first: see
[Separating the owner token on a local hub](#separating-the-owner-token-on-a-local-hub).

An environment override wins per field. GUI and IDE sessions
read the saved file without shell-profile exports.
Malformed files fail explicitly; hooks still follow their fail-open contract, while bad or
stalled `session_succession` reads fail off without invalidating `hub_url` or `token_file`.
`iris setup` never sets `session_succession` unless asked to change it, re-reading any
existing setting immediately before rename under lock-serialized compare-and-swap (with a
microsecond residual window against an un-locked external replacement); a `client.json`
disable wins on every later read.

After cutover, check unauthenticated /v1/status returns only {"status":"ok"}, doctor
authenticates, UI login sets the secure cookie, and an idle monitor remains connected
for several minutes. This repository's tests cover the hub and its clients; they do
not prove the deployed Apache, certificates or Cloudflare settings are correct.

Rollback must preserve named authentication or first close browser/login/UI API
routes at the proxy, as in [the activation rollback runbook](console-activation.md#rollback-while-preserving-the-browser-boundary).
Do not restore a previous vhost that reopens browser access to an old backend.
The owner must run `apachectl configtest` and reload Apache (for example
`systemctl reload apache2`) before that backend starts. Keep the Iris volume;
review state and backups before re-enabling the console.

The hub logs every failed authentication, and the first use of each token since it started,
by name and peer, never the secret. `serve --access-log` adds one line, about 120 bytes, for every
authenticated machine request. It is off by default, because at that rate a busy hub fills its
log in days. Enabled connector paths log a fixed method and route label with the HTTP status,
never the path. They sample refusals once per minute (see [Remote connectors](#remote-connectors)).
Those access lines omit the query string, request headers and body.

Named console accounts have repository authorization; machine processes still
share their host's bearer authority. Failed-auth logs may be flooded; use edge
limits and bounded log retention. Backups, credential
rotation, origin firewall policy and Cloudflare account security remain operator tasks.

## Remote connectors

The OAuth routes, consent page and MCP endpoint (`POST /mcp`) for claude.ai and ChatGPT connectors
([ADR 045](adr/045-remote-mcp-connector.md)) are off by default. Add `--connectors` to the
`serve` command, next to `--public-url`, to turn them on. The hub refuses to start with
`--connectors` and no `--public-url`, because the OAuth issuer is `<public-url>/mcp`. Without the
flag every connector path is an unknown path, and the console's `#/connect` page says that
connectors are off. Registered clients and their grants stay in the database either way, so
removing the flag stops the routes but revokes nothing; `iris connector client remove` does.
With `--connectors` alone, connectors only read. Pass `--connector-send` (which needs
`--connectors`) to let each person allow their assistant to send mail
([connectors.md](connectors.md#sending)).
`--connector-people`, which needs `--connector-send`, adds people to whom they may write
([connectors.md](connectors.md#writing-to-people)).
Three independent switches, each requiring `--connectors` and off by default, enable console state
changes and operator inspection over `/mcp` ([ADR 053](adr/053-connector-console-tools.md),
[connectors.md](connectors.md#console-state-changes-and-operator-tools)):
`--connector-mark-read` (`iris.mark_read`), `--connector-operate` (`iris.operate`, operator only)
and `--connector-access` (`iris.access`, operator only). Removing any of those switches strips its
scope from existing grants immediately without revoking `iris.read`. Because migration `049` adds
`ConsoleAction.actor_connector`, rolling back across this upgrade requires restoring the
pre-upgrade database backup.
`--connector-handoffs` and `--connector-handoff-updates` let an assistant read and record handoffs. They need
both `--connectors` and `--notes` ([Notes](#notes)).
`--connector-self-register`, which needs `--connectors`, lets every person who can sign in add up to
ten assistants of their own on the console's Account page, with any HTTPS callback
([connectors.md](connectors.md#in-the-console), [ADR 050](adr/050-self-service-connector-clients.md)).
Without it only the owner registers clients. Removing it stops new registrations and keeps the
existing ones; `iris connector client list` shows whose each client is. Two consequences to know before
you turn it on:

- **Links that leave the hub.** Whoever can add an assistant with a callback of their choice can make
  a link to this hub that sends a browser on to that address, without a sign-in.
- **A restored backup brings removed assistants back,** without their connections. Ask people to look
  through **Assistants you added** after a restore, above all anyone who removed one because its secret
  had leaked.

Discovery routes are registered only when enabled, so `/.well-known` behaves like any unknown
path while connectors are off. Migration 040 keeps issued grants and rotates the key for pending
consent. Start a fresh authorization for any consent page left open during the upgrade.
Connector logging uses fixed route labels and samples refusals once per minute after the Host
check. Refusals include OAuth errors redirected to the callback (`302`), and the MCP
`subscriptions/listen` refusal, tool calls over a grant's limit and replies over the size caps,
which answer `200`. A sampled refusal line ends with `suppressed=N`, the
refusals left out since the previous one, so a refusal flood shows in the log without filling it.
Every other connector response logs one line, bounded only by the rate windows. The hub caps MCP
requests at four concurrent response slots, three per account, from the body read to the last
write, and applies a write deadline to every connector reply. It cannot apply one to a reply that
Go's HTTP server sends before the hub sees the request, such as `400` for a malformed header or
`431` for one that is too large. The startup and hourly retention sweeps prune
connector history in short transactions of up to 256 rows per table, repeating while a batch is
full, up to 64 per run. Connector expiry uses a clock that follows monotonic time while the hub
runs, so a wall clock that steps back revives nothing. Each connector write and cleanup persists
that clock. After a restart with the wall clock set back, a credential that expired after the
last persisted time can work again for at most its own lifetime (ADR 045, Clock rollback). A
restart ends any consent page left open. Refusals sent before the
whole body is read close the connection without waiting for the rest.
The existing proxy rules already pass `/mcp` and `/.well-known/` to the hub. Check that nothing at
the edge (Cloudflare rules, another `/.well-known/` alias such as the ACME webroot) answers
`/.well-known/oauth-*` first. Setting up a client in each assistant is in
[connectors.md](connectors.md).

## Notes

Handoffs and preferences ([ADR 057](adr/057-scoped-notes.md), [api.md](api.md#notes)) are off by default. Add
`--notes` to the `serve` command to turn them on. Two things to know before you do:

- It is only for a hub on which you can keep [the rule for backups](#backups-with-notes).
- **After a restore from a backup, nobody can read the notes that it holds.** A later version can't open them in that
  installed copy either ([Restoring a backup with notes](#restoring-a-backup-with-notes)). If you need your notes
  after a restore, leave them off until a version of Iris can do that.

| Switch | Default | Does |
|---|---|---|
| `--notes` | off | Turns notes on |
| `--notes-days` | the stored value, 30 at first | How many whole UTC days of history a read can go back, 1 to 30. Needs `--notes` |
| `--notes-versions` | the stored value, 100 at first | How many recent versions of each note count, 1 to 100. Needs `--notes` |
| `--connector-handoffs` | off | Lets an assistant list and read handoffs for a person who agrees. Needs `--connectors` and `--notes` |
| `--connector-handoff-updates` | off | Lets it record handoffs too. Needs `--connector-handoffs` |

- **`--notes` opens the handoffs of every repository at once,** except where a restore has closed them. All its
  agents, and all people with access to it, can read them. Agents, operators and members with `rw` can also record
  them. An agent on a member's computer needs `rw` for both. In the console an operator can limit agents and
  assistants to reading, or shut them out, for each repository.
- **Turning `--notes` off deletes nothing.** Nobody can read or record a note then, and the limits on history go on
  applying. In the console an operator can still purge all handoffs of a repository. Deleting a single one takes its
  ID and [the console's API](api.md#handoffs-and-preferences), because nothing lists it any more. Over that API
  people can also delete and purge their own preferences.
- **Take the other four switches away together with `--notes`.** With any of them and without `--notes` the hub
  doesn't start, and then there is no mail and no claim either.
- **The hub stores both limits.** A start without one of these switches keeps the value of the last one.
- **A stricter limit applies at once, and a looser one brings nothing back.** After you lower
  `--notes-versions`, the hub first removes the old versions from every note that isn't closed, and keeps the new
  limit until that is done. Both limits also wait for
  [the recovery after a restore](#restoring-a-backup-with-notes). The hub starts all the same, and its log says
  which limits it keeps.
- **The two connector switches change no existing connection.** Each person has to connect the assistant again and
  tick the new box. Taking a switch away takes the right from every connection at once. Without
  `--connector-handoffs` there is no recording either.

### The commands for notes

The commands below are written for a hub without a container. There are two kinds:

- **`iris admin notes status` and `confirm-day` ask the running hub,** and it answers only the owner's token. For a
  hub in a container, run them inside it:

  ```sh
  docker exec iris /iris admin --owner-token-file /data/hub.token notes status
  ```

  On a computer whose client has a token of its own, they need `--owner-token-file` too
  ([the owner's file](#separating-the-owner-token-on-a-local-hub)).
- **`iris admin notes reconcile` and `reopen` work on the database of a stopped hub.** They ask no hub, and they
  refuse `--owner-token-file`. For a hub in a container, stop it, and give each command a container of its own, with
  the image and the volume of the stopped one:

  ```sh
  docker stop iris
  docker run --rm --pull never --network none --volumes-from iris \
    "$(docker inspect --format '{{.Config.Image}}' iris)" \
    admin notes reconcile /data/iris.db --no-final --days 30 --versions 100
  ```

### Check the clock before the first start

**The clock of the hub's computer must be right before a version with notes starts for the first time, on every hub,
with notes on or off.** That start stores the current UTC day in the database, and the day never goes back. A
database where this day lies in the future behaves as if that day had come: new versions carry its date, and history
stays for longer than the limit until the real time has reached it. No command moves the day back.

- **Before the upgrade:** compare `date -u` on the computer with another clock that you trust.
- **After it, and again before you turn notes on:** compare `recorded day` and `clock day` in
  [`iris admin notes status`](#the-commands-for-notes). They should be the same.
- **If the recorded day lies in the future** and nobody has used notes yet, correct the clock and go back to the copy
  from before the upgrade. Then upgrade again. Mail and claims from the time in between are lost.

### Backups with notes

**Turn notes on only if every backup is removed after 30 days, and write that rule down for your hub.** Deleting a
note removes it from the database. It can't remove it from a copy. The rule covers:

- what `iris admin backup` makes, also the copy that you keep off the hub's volume;
- [plain copies](#going-back-with-a-plain-copy), and a database with its `-wal` file that you keep before a rollback;
- snapshots of the volume or of the whole computer.

Iris deletes no backup and can't find one. A copy that nobody looks after can keep a deleted note for good. In
the database itself deleted text can stay on free pages and in `iris.db-wal` until SQLite uses them again.

**A plain copy is no way back for a database that holds notes.** It has no restore marker, so the hub takes it for
its own database after an ordinary restart. Deleted notes would be there again, and nothing would close them. Use a
backup by `iris admin backup` instead. On a hub that enforces host-bound tokens, going back to one ends all of
them. A plain copy from before the upgrade that brings notes holds none and isn't affected.

### When the clock has jumped

History expires by whole UTC days, and only the hub's maintenance records a new day. It checks at startup and at
every full minute, so also at midnight UTC. A busy writer can delay it. Until the day is recorded, listing, reading
and recording notes answer `temporarily_unavailable`. Deleting notes goes on, and so do mail and claims.

**The clock is right, and the answer stays.** Then the hub can't write: the writer is busy, or the storage fails.
The hub tries again at most once a minute. Look for the cause as for any other failed write.

**The clock is ahead by more days than `--notes-days`.** Then the hub stops recording days by itself, because a
wrong clock would expire history for good. It checks this at every start as well, so a hub that was off for that
long stops too, and its log repeats the reason once an hour. `iris admin notes status` shows three days:

- `recorded day`: the last day that the hub stored in the database;
- `clock day`: the day that the clock of the computer shows now;
- `observed day`: the latest day that this process has seen. It goes back only with a restart.

Check the clock of the computer first:

1. **The clock is wrong, or it was wrong until now:** correct it, then restart the hub. The restart drops the wrong
   day, and nothing has expired. Before the restart `observed day` is later than `clock day`, and the hub refuses to
   confirm it.
2. **The clock is right, and the hub was off for that long:** `observed day` and `clock day` are the same. Confirm
   that day. The hub then records it, and history beyond the limit expires:

   ```sh
   iris admin notes confirm-day --stream 7d2e... --previous-day 2027-01-12 --day 2027-03-02
   ```

   `--previous-day` takes `recorded day`, and `--day` takes `observed day`. The hub compares all three values with
   its clock and its database at that moment, and changes nothing if one of them doesn't match.

Don't confirm a day only to end the pause. Nothing brings expired history back.

**A smaller jump stays unnoticed.** If the clock was ahead by no more days than the limit, the hub may have recorded
a day that is still to come, and history has expired too early. Correcting the clock doesn't bring it back. Until the
real time reaches that day, new versions carry a time from that day. What applies now isn't affected.

### Restoring a backup with notes

A backup holds what was true when it was made. Since then notes may have been deleted or corrected, rights taken
away and limits lowered, and a restore undoes all of that. So after a restore every scope is closed, an empty one
too: nobody can list, read or change a note there, and agents and assistants are shut out of the handoffs. Mail and
claims go on. A restart or `--notes` opens nothing. Until you have set the limits again, no history expires, and new
repositories and accounts can't use notes either.

`iris admin notes status` shows how many scopes are closed and how many of them hold notes, without names or
text.

**A scope without notes can open again. One that holds notes stays closed for good.** Nothing in a restored
database shows which of its notes were deleted, corrected or withdrawn after the backup. This version doesn't compare
it with the database that it replaces, and it keeps nothing that a later version could use for that. So no version
can open these notes in the copy that you installed. They stay in the database, and nobody can read them.

1. **Restore the backup** as described [above](#retention-and-restore-adr-006). On a hub with the named console that
   takes [two restores](console-activation.md#restore-a-database-with-browser-access-isolated), the private candidate
   and then the target. Review the accounts, roles and grants on the candidate: whoever can read a repository will be
   able to read its new handoffs.
2. **Stop the target after its first start,** before you open the public address, and set the limits. Take those of
   the hub that you replace, or stricter ones. `--no-final` says that you have no proof about the old notes:

   ```sh
   iris admin notes reconcile iris.db --no-final --days 30 --versions 100
   ```

   This changes nothing. It shows the limits before and after, and its last line is a value that stands for the
   state that it looked at. Run it again with that value to make the change:

   ```sh
   iris admin notes reconcile iris.db --no-final --days 30 --versions 100 --apply --reviewed 5c1f...
   ```

   It works once after each restore, and the scopes stay closed.
3. **Open the scopes without notes,** in the same two steps. The first command shows which ones would open, and the
   value:

   ```sh
   iris admin notes reopen iris.db --all
   iris admin notes reopen iris.db --all --access-reviewed --reviewed 90ab...
   ```

   It also lists who can reach these projects: accounts, computers and connected assistants, and the addresses by
   which Iris knows each project. A path on a computer appears only as a reference, because anybody who sees your
   terminal could read it.

   With `--access-reviewed` you say that you have looked at this list and done the review of step 1. Iris can't check
   that. If anything has changed since the preview, a role or a grant too, the value doesn't fit any more, and the
   command changes nothing. Look at a new preview.
4. **Start the hub and open the public address.** Then turn sharing on again in the console, for each repository
   whose handoffs agents and assistants may use.

For a hub in a container, run these commands [as shown above](#the-commands-for-notes).

Stop everything else that writes to the file as well, such as an SQLite shell. The commands take the hub's lock, and
another program doesn't look at it. A command that refuses leaves limits, scopes and notes as they were. With
`--apply` or `--access-reviewed` SQLite can still tidy its own files beside the database. Without them the database is
opened for reading only.

**To use a scope again that holds notes, give up its notes.** That works for one named scope at a time, again in
two steps, and it can't be undone:

```sh
iris admin notes reopen iris.db --repository rp_... --discard
iris admin notes reopen iris.db --repository rp_... --discard --access-reviewed --reviewed 41d8...
```

It deletes the notes of the repository and opens the scope empty. `--account` does the same for the preferences of
one person.

A purge in the console does the same for an operator with the handoffs of a repository. Each person can do it with
their own preferences, over [the console's API](api.md#handoffs-and-preferences). It works while the scope is closed,
and the scope needs no `reopen` after it. People can use it as soon as step 2 is done. The console doesn't ask
whether you have reviewed who has access, so do that first. Sharing stays off here too until an operator turns it on.

A restore doesn't bring back what was recorded after the backup, as with mail.

## Computers that people add

Only the owner issues host tokens, unless the hub runs with `--host-self-register`
([ADR 051](adr/051-account-scoped-host-tokens.md)). With it, every enabled account can add up to ten
computers of its own with `iris setup --enroll`
([join-hub.md](join-hub.md#adding-your-own-computer)). The codes come from the console. While that is
closed, the hub runs as usual, says so in its log at the start, and adds no computers. Decide first
whether you want what follows from the switch:

- **A member's computer** works only in the repositories where the member has `rw`. Take that away, or
  disable the account, and its sessions and claims there end at once.
- **An operator's computer** works in every repository, like a token from the owner. A member who
  becomes an operator takes their computers along.
- **A stolen console password** is enough to add a computer. Changing the password later doesn't remove
  it, so look at the account's computers too. The person sees and removes theirs under **Your
  computers** on the Account page. For the owner, `iris token list` shows them with
  `owner=<account>`, and `iris token revoke` removes them.

The switch controls new computers only. Without it the existing ones keep working. Creating a code,
using it and removing a computer are in the console's audit table (`ConsoleAction`), without the code.
The proxy rules below already pass `/v1/enroll` to the hub.

Hubs older than this feature ignore the owner of a token, so on them a member's computer reaches every
repository. Never put an older image on a database that has such tokens: use the
[rollback with a backup restore](compatibility.md#rollback-in-release-notes).

## Replacing an existing vhost

Do not replace a working vhost with `deploy/apache-iris.conf`. That file is a reference for a new
host. An existing vhost carries certbot's TLS options and its own ACME webroot, and swapping those
can break certificate renewal without any immediate symptom. Change only the proxy lines, keeping a
copy of the file for rollback:

```apache
ProxyPass "/v1/ui/watch" "http://127.0.0.1:7878/v1/ui/watch" upgrade=websocket timeout=3600 retry=0
ProxyPass "/v1/watch" "http://127.0.0.1:7878/v1/watch" upgrade=websocket timeout=3600 retry=0
ProxyPass "/" "http://127.0.0.1:7878/" timeout=60 retry=0
ProxyPassReverse "/" "http://127.0.0.1:7878/"
```

The WebSocket lines must come first, because Apache uses the first match. Check that the vhost also
removes client-supplied `X-Forwarded-*` and `Forwarded` headers and then sets `X-Forwarded-Proto https`.

## Separating the owner token on a local hub

A local hub that `iris setup` installs as a new one needs none of this. The service reads the owner's
token from `owner.token` in Iris's configuration directory and enforces host tokens, and setup puts a
token for this computer into `hub.token`. Commands for the owner then need the option:
`iris token --owner-token-file OWNER-PATH`, and the same for `iris admin` and `iris connector`. Every
program that runs under your account can read `owner.token`, so this protects no secret from an agent
that looks for it. If the hub's database is lost, this computer's token is unknown to the next one:
delete `hub.token` and run `iris setup` again.

If setup finds a database or a client token, it leaves the credentials as they are, because that file
can be the only one that opens the database. Unless the service was installed with another
`--token-file`, the service and the client then share one `hub.token`. The service reads that
file as its owner credential when it starts. A host token installed there becomes the owner
credential at the next service restart, and the previous owner token stops working. Setup warns
whenever a local `--host-id` plan finds the service and the client token naming the same file,
whether or not the ID changes. It does not move the owner token, and nothing stops a host token
from being written there. Migrate first, as ADR 040 describes: copy the current owner token to a
separate private file (0600 on Unix or an owner-only DACL on Windows), run
`iris service install --token-file OWNER-PATH` (which restarts the managed hub with a short
interruption so the new owner file takes effect), and check owner access there with
`iris token --owner-token-file OWNER-PATH list`. Then issue and install a bound client token
using the [cutover runbook](host-token-cutover.md#4-issue-and-install-one-token-per-installation).
The `iris admin` commands that call the hub take the same option, also before the subcommand.
ADR 040 also asks for the owner secret to be rotated at cutover, since a copy of it stayed
in the client file until now.

## Moving a host to its own token

Issue one revocable label per installation. Bind each to the exact logical
host ID the client already sends. The hub enforces the binding from the
first request, including in compatibility mode. Owner commands still
require the separate owner file.

**Owner.** Write the new credential directly to a private file. The
destination directory must already be protected.

```sh
umask 077
iris token --owner-token-file "$owner" add --host-id workstation workstation-linux > "$stage"
```

In compatibility mode, omitting `--host-id` creates a legacy unbound token.
Follow the [host-token cutover runbook](host-token-cutover.md) to install a
bound replacement at the existing path, confirm `token scope: bound` in
doctor, exercise coordination and retire the old credential. An open watch
uses the original bearer until the socket reconnects.

### Revoking a host token

`iris token revoke <host>` takes effect at once. Measured with a Claude Code session still running:

- `iris doctor` on the host reported `token: not valid (token was rejected)` and exited 1.
- Hooks failed open, as D3 requires: the edits were allowed but not claimed, and recorded in
  `hook-failures.log`. Each one also told the model: "Iris: the hub rejected this host's token, so
  this session's edits are allowed but not claimed, and other agents cannot see them." The model
  quoted it and asked for `iris doctor`.
- `whoami` failed with `unauthorized`, because it proves its binding to the hub instead of answering
  from cache.
- `iris watch` printed one line, "Iris: the hub rejected this host's token, so notifications have
  stopped.", and printed nothing more while it retried.
- The hub logged `reason="revoked token \"<host>\""`. An unknown token logs `unknown bearer token`,
  and a missing one `bearer token required`. For a request that lists or reads handoffs the reason is always
  `invalid or revoked bearer token`, without a name.

Edits still go through unclaimed until the host has a working token. So revoke a host's token only
after its sessions have ended, or after its file holds a replacement.
