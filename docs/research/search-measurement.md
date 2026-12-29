# Measuring scoped search before ADR 048, slice 5

This Linux experiment compares the shared message index with one external-content
FTS5 index per repository. It runs only when explicitly selected. It makes no
network calls and does not start a hub server. It uses the store's SQLite driver.

## Run

Reserve the machine for a full measurement. Use a private scratch directory on
the filesystem being measured. Build once from the revision under review.

```sh
CGO_ENABLED=0 go test -c -o "$HOME/iris-search.test" ./internal/store
IRIS_MEASURE_SEARCH=smoke "$HOME/iris-search.test" -test.run '^TestMeasureSearch$' -test.v
```

The smoke test uses 530 messages, 1,160 deliveries, five repositories and two
writes per case. It skips the separate large mailbox experiment.

For a full synthetic case, start with the following command. Set `TMPDIR` to a
directory on the host disk for one series and on tmpfs for the other. The
directory must exist. Leave at least 2 GiB available for the test.

```sh
IRIS_MEASURE_SEARCH=synthetic IRIS_SEARCH_REPOS=25 IRIS_SEARCH_CROSS=5 IRIS_SEARCH_BATCH=500 \
  "$HOME/iris-search.test" -test.run '^TestMeasureSearch$' -test.v
```

Use 25, 55, 100 and 200 repositories, cross-repository percentages of 5 and 30,
and backfill limits of 250, 500 and 1,000. Run cases sequentially. Once per
filesystem include the separate mailbox experiment. Set
`IRIS_SEARCH_SKIP_AGENTS=1` for repeated cases. Each run seeds 53,000 messages
and 116,000 deliveries. The message text repeats, so use the measured file and
index sizes when comparing results. This fixture does not model every table of
a live hub.

### Offline run

Use an authorized standalone copy made with `iris admin backup`, on the host
where the copy is kept. Never point this test at the live database. Keep the
backup and the scratch directory private. Allow four times the backup size plus
128 MiB of free space. More can be needed with many cross-repository deliveries.

```sh
IRIS_MEASURE_SEARCH=backup IRIS_SEARCH_BACKUP="$private_backup" IRIS_SEARCH_BATCH=500 \
  "$HOME/iris-search.test" -test.run '^TestMeasureSearch$' -test.v
```

The supervisor opens a regular file read-only and refuses symlinks and SQLite
sidecars. The worker copies its bytes into a private directory. Only the clone
is opened with SQLite. The clone must have the restore marker and schema 51 or 52.
The worker uses one Go processor and a nice increment of 15. The supervisor
stops it after five minutes, or fifteen for a full synthetic run. It removes
scratch files on normal return, worker failure or timeout. An external kill of
the supervisor or a machine crash can leave private files behind.

The offline run adds four isolated test repositories to the clone. This keeps
the write comparison independent of the identities in the backup. It uses ten
samples per write case, serial agent scans and no concurrent writers. The
`source` counts precede these additions. It measures the populated repositories
plus those four. The synthetic and smoke cases instead include the four in the
requested total.

## Read the result

Use the single JSON value following `IRIS_SEARCH_RESULT`. A failed stage or
nonzero exit makes the run incomplete. The report carries aggregate metrics
only. A small sample's p99 can be its maximum.

- Compare `before_build` and `built` for the extra space. The former includes
  the scope table and baseline writes. Each size sample records the WAL before
  a truncating checkpoint and uses SQLite page counts and `dbstat` afterwards.
  Compare `incremental`, `after_forget` and `optimized` for the two deletion
  gaps and subsequent index optimization. All three have the same catalogs.
- The write series cover one, two and four repository memberships. They time
  SQL callbacks, commits, lock waits and holds separately. The synthetic build
  adds two messages on opposite sides of its cursor and checks both. The
  single and 30-writer probes measure writer access with a short catalog query.
  They exclude transport, Git, authorization and hook startup.
- The first reopen requests eviction of the private database from the page cache.
  The kernel may ignore this hint. The second reopen uses the same file.
  Each includes a real `Store.Open`, followed by catalog loading and a scoped
  SQL search. On an offline clone this first search uses an isolated test
  repository. It measures the cost of opening a populated store and querying
  known postings. The separate agent scan samples the original mailboxes.
  The return from an older writer is modeled separately by dropping
  indexes and resetting their flags in one transaction. This is a cost estimate
  for the proposed design. It does not implement a production feature epoch.
- The vacuum checks compare every message ID and row number before and after
  `VACUUM INTO`, then repeat with two deletion gaps. They check SQLite integrity,
  the shared FTS index against its external content, four scoped indexes for
  internal integrity, and one known posting in all five. They do not prove
  identity preservation for every future SQLite version or every term.
- The synthetic mutation series measures the index work for delivery handover
  and forgetting a message, then repository merge and destination rebuilding.
  It runs after optimization and uses the selected batch limit for the rebuild.
  The `after_merge` size and the following invalidation cover one fewer catalog.
  On schema 51 a local model of the scope triggers supports the exercised
  operations. The experiment leaves the migration version unchanged.
- The separate agent scan uses the actual search limiter, read snapshot and
  private in-memory index. It omits session lookup. A synthetic mailbox has
  100, 1,000, 5,000 or 20,000 messages with 128-byte or 16 KiB bodies.
  The report samples Go heap usage and checks the 1,000-message and 4 MiB
  bounds. Offline scans exclude the test repositories and report combined
  counts for up to two mailboxes with the most remaining deliveries. With no
  eligible mailbox, `agent_search` is an empty array.
