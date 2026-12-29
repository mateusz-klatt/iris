# ADR 054: Staged-only differences in shell reconciliation

Status: Accepted (2026-12-26), confirmed by `antigravity-home-iris-2` (Carbon) and
`antigravity-holzera-iris` (Coordinator) under the owner's delegated authority (Iris decision
records `ms_aa899a5de28b2f2aa8994e6296d78151` and `ms_881f00531ae33537ef59d5b10087c76e`).
Resolves the design question in [#640](https://github.com/mateusz-klatt/iris/issues/640) and
amends D12 in [docs/architecture.md](../architecture.md). Composes with
[ADR 018](018-reduced-reconcile-scope.md), [ADR 033](033-claims-in-the-file-repository.md), and
[ADR 037](037-worktree-scoped-auto-claims.md). Implementation follows in a separate pull request.

## Context

Under D12, each shell tool call runs `git --no-optional-locks status --porcelain -z` before and
after the command (`internal/gitinfo/status.go`). The hub stores the latest map in
`ShellSnapshot` (or `ReducedShellSnapshot` under ADR 018) and `shellChanges`
(`internal/store/shell_scope.go`) treats every path whose two-letter porcelain code changed
(`previous[p] != current[p]`) as `changed`, checking conflicts and taking automatic claims
(`internal/store/reconcile.go`).

Commands that move `HEAD` without touching the working tree — notably `git reset --soft HEAD~N`
when squashing or amending commits — make clean files appear with staged-only porcelain codes
(`M `, `A `, `D `, `R `). Under repository-scoped claims (the default), every file in the reset
commit is automatically claimed across all checkouts of the repository and triggers false
`"Shell edit detected"` conflict warnings if another worktree holds any of those paths, even
though the command did not write a single byte to the working tree.

### Why porcelain codes alone cannot decide

As verified in [#640#issuecomment-7650870520](https://github.com/mateusz-klatt/iris/issues/640#issuecomment-7650870520),
the porcelain transition `"" -> "M "` (and similarly `"A "`, `"D "`, `"R "`) is produced
identically by commands that leave the working tree untouched and commands that modify it:

| Command | `before` -> `after` (`XY`) | `HEAD` changed? | Working tree changed? | Desired D12 outcome |
|---|---|---|---|---|
| `git reset --soft HEAD~N` | `""` -> `"M "` / `"A "` / `"D "` / `"R "` | Yes | No | Ignore (no new claim, no warning) |
| `git reset --soft HEAD~N && edit a && git add a` | `""` -> `"M "` | Yes | Yes (`a` only) | Claim `a` only; ignore untouched paths |
| `git reset --soft HEAD~N && edit a` (unstaged) | `""` -> `"MM"` | Yes | Yes (`a`) | Claim `a`; ignore untouched `Y == ' '` paths |
| `git cherry-pick -n <sha>` | `""` -> `"M "` / `"A "` / `"D "` / `"R "` | No | Yes | Claim all |
| `edit a && git add a`, `git apply --index` | `""` -> `"M "` / `"A "` / `"D "` | No | Yes | Claim all |
| `git rm a`, `git mv a b` | `""` -> `"D "` / `"R "` | No | Yes | Claim all |
| `edit a && git commit && git reset --soft HEAD~2` | `""` -> `"M "` | Yes | Yes (`a`) | Claim `a`; ignore untouched paths |

A rule based solely on porcelain codes would therefore either keep claiming `git reset --soft`
or silently drop real edits from `git cherry-pick -n`, `git rm`, `git mv`, and `edit && git add`.

### Measured Git behaviour (Windows 11, Git `2.56.1.windows.2`, `core.autocrlf=true`)

Scratch-repository measurements taken on 2026-12-26 with `core.autocrlf=true` active established
five concrete facts:

1. **`git reset --soft HEAD~1`** (covering modified `a.txt`, added `added.txt`, deleted
   `del.txt`, and renamed `ren_old.txt -> ren_new.txt`): `git status --porcelain` emits `M `,
   `A `, `D `, `R `, while `git --no-optional-locks diff-index --cached --raw --no-renames -z <before.HeadOID>`
   emits **nothing** (`0` records), with zero CRLF false positives.
2. **Stale stat / mtime bump (`git reset --soft HEAD~1` + touching `a.txt` without changing
   content):** `git diff-index` *without* `--cached` falsely reported `a.txt` with a zero
   destination OID (`000000... M a.txt`) because `--no-optional-locks` leaves the index stat cache
   unrefreshed. `git diff-index --cached` still emitted **nothing** because it compares pure index
   and tree OIDs without reading working-tree files or stat entries.
3. **Compound reset + real edit (`git reset --soft HEAD~1` + editing and staging `a.txt`):**
   `git diff-index --cached --raw --no-renames -z <before.HeadOID>` emitted **only** `M a.txt`,
   leaving untouched `added.txt` and `del.txt` unreported.
4. **No path arguments needed:** `git diff` rejected `--pathspec-from-file=- --pathspec-file-nul`
   (exit `129`). Plumbing `git diff-index --cached --raw --no-renames -z <before.HeadOID>` needs
   no path arguments at all, avoiding Windows' 32 KiB `CreateProcess` command-line limit,
   pathspec globbing on filenames such as `-weird.txt` or `[a]`, and user `diff.external`
   porcelain configuration.
5. **`git reset --mixed HEAD~1`:** Leaves ` M a.txt`, ` D del.txt`, and `?? added.txt`
   (`Y != ' '`). Because `--mixed` rewrites the index, `diff-index --cached` cannot prove the
   working tree unchanged, and `git diff <before.HeadOID>` reported `D added.txt` even though
   `added.txt` remained intact on disk as `??`.

## Options

| Option | Benefit | Cost and limit |
|---|---|---|
| 1. Porcelain-code rule on the hub only | Zero hook or wire changes. | Rejected: misses real writes from `git cherry-pick -n`, `git rm`, `git mv`, `git apply --index`, and `edit && git add`. |
| 2. Working-tree `stat` / `mtime` / content hashing in `before` | Could detect unchanged already-dirty files. | Rejected as primary rule: clean files before `git reset --soft` are absent from `before.Status`, so `before` has no entry for them without scanning the whole tree; filesystem `mtime` granularity (4–10 ms Linux ticks, preserved mtimes on `cherry-pick`/`cp -p`) causes false negatives; hashing large dirty files risks the 300 ms D3 budget. |
| 3. **Choice A1 (lean `diff-index --cached` + truthful `Status` + complement wire fields)** | Exact equivalence for newly-appearing staged-only paths (`Y == ' '`); zero extra git calls on the common `HEAD`-unchanged path; zero worktree disk reads or CRLF/stat noise when `HEAD` moves; ~30 B wire overhead on large resets; zero SQLite migrations and zero new routes; safe fallback on older hubs and any failure. | Does not cover `git reset --mixed` (`Y != ' '`), transitions on already-dirty paths (`" M" -> "M "`), a second consecutive `reset --soft` changing an already-staged file's `X` code (`"M " -> "A "`), or reftable/unborn `HEAD`. |
| 4. Extended Choice A2/A3 (add `git diff` + `ls-tree`/`hash-object` for `--mixed` and/or bounded worktree digests for already-dirty paths) | Also suppresses `git reset --mixed` and `git add` / `git restore --staged` on already-dirty paths. | Reads worktree files on `--mixed` (budget risk on large files inside 300 ms); changes existing `" M" -> "M "` renewal expectations (`internal/store/reconcile_test.go`); adds complexity for narrower cases. |

## Decision

Adopt **Ignore** for proven working-tree-unchanged staged differences, implemented via **Option 3
(Choice A1)**.

### 1. Policy: ignore unchanged staged-only differences, keep truthful baselines and `iris guard`

When a path's working-tree content is positively proven unchanged across a shell command, D12
reconciliation neither creates/renews an automatic claim for it nor emits a `"Shell edit
detected"` conflict warning.

The hub still records the complete, truthful `git status` map in `ShellSnapshot` (or
`ReducedShellSnapshot`). Consequently:

- A later working-tree edit to that path (for example `"M " -> "MM"` or an edit tool call) is
  detected and claimed normally.
- If a later command's `PreToolUse` times out or is absent, the hub baseline already holds the
  staged-only entry, so the next `PostToolUse` does not falsely claim it.
- D10 claim release (`revokeLeft`) continues to see every path that stays in or leaves `git
  status`.
- `iris guard` continues to check all staged paths against other worktrees' claims at `git
  commit` time.

### 2. Working-tree equivalence theorem (`diff-index --cached`)

Let $H(p)$, $I(p)$, and $W(p)$ denote the state of path $p$ in `HEAD`, the index, and the working
tree respectively. Consider any path $p$ that was **absent from `before.Status`** and appears in
`after.Status` with a staged-only two-byte code (`X` $\in \{\text{M}, \text{A}, \text{D}, \text{R}, \text{C}\}$
and **`Y == ' '`**):

1. Absence from `before.Status` means $W_{\text{before}}(p) = H_{\text{before}}(p)$. (Under ADR 018
   reduced scope with `--ignore-submodules=dirty`, a submodule gitlink `160000` satisfies the same
   equivalence for its recorded commit OID.)
2. `Y == ' '` in `after.Status` means `git status` already confirmed
   $W_{\text{after}}(p) = I_{\text{after}}(p)$ under the checkout's `core.autocrlf`,
   `.gitattributes`, `core.filemode`, and submodule ignore rules.
3. Therefore:
   $$W_{\text{after}}(p) = W_{\text{before}}(p) \iff I_{\text{after}}(p) = H_{\text{before}}(p)$$

Execution rules in the hook:

- **Fast path (`before.HeadOID == after.HeadOID`):** Because `X != ' '` already implies
  $I_{\text{after}}(p) \neq H_{\text{after}}(p) = H_{\text{before}}(p)$, the hook runs **zero**
  extra git commands and sends no `staged_verified` flag. `git cherry-pick -n`, `edit && git add`,
  `git apply --index`, `git rm`, and `git mv` keep zero-overhead detection.
- **HEAD-moved path:** Only when all of the following hold:
  1. a valid matching local `before` witness exists (Decision 4),
  2. `before.HeadOID != ""`, `after.HeadOID != ""`, and `before.HeadOID != after.HeadOID`, and
  3. `after.Status` contains at least one path absent from `before.Status` (checking raw and
     `path.Clean` spellings) with `Y == ' '` (`M `, `A `, `D `, `R `, `C `),

  the hook runs one bounded plumbing command under the existing shell reconcile context and
  `gitinfo.WithStopper`:

  ```text
  git --no-optional-locks diff-index --cached --raw --no-renames -z <before.HeadOID>
  ```

  Any path emitted by `diff-index --cached` (whose records are `:... <status>\0<path>\0` with
  `--no-renames`) has $I_{\text{after}}(p) \neq H_{\text{before}}(p)$ and is kept in
  `staged_changed`. Any newly-appearing `Y == ' '` path *not* emitted by `diff-index --cached` is
  proven unchanged in the working tree.

- Commands that move `HEAD` without leaving newly-appearing `Y == ' '` paths (such as `git
  commit`, clean `git switch`, or clean `git merge`) skip `diff-index --cached` completely.
- Compound commands such as `edit a && git commit && git reset --soft HEAD~2` still satisfy
  $I_{\text{after}}(a) \neq H_{\text{before}}(a)$, so `diff-index --cached` emits `a` and `a`
  remains claimed.

### 3. Wire contract and store semantics (zero migrations, zero new routes)

- **Truthful `Status`:** `Status` (`map[string]string`) continues to carry the full `git status`
  output unchanged.
- **Complement encoding for `64 KiB` budget:** The hub caps machine request bodies at `64 KiB`
  by default (`MaxRequestBytes` in `internal/hub/hub.go`), and `gitinfo.StatusScope` caps status
  stdout at `48 KiB`. Listing unchanged paths on the wire would duplicate every path string and
  could push a large `git reset --soft` over `64 KiB`. Instead, `after` requests on
  `POST /v1/shell/reconcile` and `POST /v1/shell/scoped` carry two optional fields:
  - `staged_verified` (`bool`, `omitempty`): `true` only when the hook positively ran
    `diff-index --cached` against a verified matching `before` witness.
  - `staged_changed` (`[]string`, `omitempty`): sorted, cleaned paths emitted by
    `diff-index --cached` intersected with newly-appearing `Y == ' '` paths in `Status`.
  On a 1,500-file pure `git reset --soft`, `staged_changed` is empty and the extra wire payload is
  roughly 30 bytes. If `diff-index --cached` hits its stdout cap, returns an error, or adding
  `staged_changed` would exceed the hook's request-size safety margin, the hook omits
  `staged_verified` and falls back conservatively to existing D12 behaviour.
- **Hub validation (`internal/store/reconcile.go`):**
  - On `kind == "before"`, `staged_verified: true` or non-empty `staged_changed` is refused with
    `bad_request`.
  - Every entry in `staged_changed` is validated with `cleanPath` (and must be non-empty);
    invalid entries fail with `bad_request`.
- **Store filtering and `revokeLeft` composition (`internal/store/reconcile.go`):**
  - Filtering runs **immediately after** `changed, left := shellChanges(previous, status, r.Scope)`
    and **before** `cleanStatusPaths(changed)` and `unchangedPaths(status, changed)`, keeping
    `checkPaths`, `revokeLeft`, and `autoClaim` mutually consistent in one transaction.
  - When `r.StagedVerified` is true, a path `raw` in `changed` is dropped iff:
    1. neither `raw` nor `path.Clean(raw)` matches any key in `previous` (checked across cleaned
       spellings of `previous` as well as raw keys, so `dir/` vs `dir` cannot bypass `previous`),
    2. `status[raw]` is a two-byte staged-only code (`X` in `MADRC`, `Y == ' '`), and
    3. `path.Clean(raw)` is not in `r.StagedChanged`.
- **Mixed-version and rollback compatibility:**
  - Machine shell reconcile routes decode via `encoding/json.Unmarshal`, which ignores unknown
    fields. A newer hook sending `staged_verified` / `staged_changed` to an older hub keeps
    working with zero errors, zero lost baselines, and zero false releases (falling back to
    existing D12 behaviour on the older hub).
  - An older hook talking to a newer hub omits `staged_verified` and behaves identically to today.
  - No SQLite migration and no new HTTP route are required.

### 4. Local receipt on Linux, macOS and Windows (updated by #1018)

- The receipt replaces the staged-only witness. It names the client, session, worktree,
  Execution, generation and scope, and includes the call ID if the client provided a
  verified one. The after hook checks those fields before asking the hub to compare. For
  a combined request the hub checks the client, session and generation. The hook also
  checks the Execution ID if it has an exact local record for that generation. A separate
  registration gives the hook both values directly. When a receipt matches the call and
  scope but local generation proof is missing or older than the receipt, the after hook
  registers separately and checks the returned pair against the receipt using the
  snapshot it already took.
  Two known worktree IDs decide whether the checkout matches. With either ID missing,
  the hook compares paths using the hub's spelling rules.
- The before hook clears the slot before starting its shell budget, under the outer hook
  deadline. If the file removal stalls, the outer runner can still return on time. The
  hook writes the receipt only after a successful hub answer and local admission. Each
  verified call ID has its own slot, named by a hash. The after hook takes it once by
  renaming it before reading. Without a verified ID, the session shares a slot that after
  hooks read without taking. The next before hook clears it. An event with a verified ID
  cannot use the shared slot.
- The hook writes a temporary file and renames it into the slot. It uses the owner's
  session directory. Saving and taking use the shell budget, 300 ms for a local hub or
  one second for a remote hub. Clearing, saving and taking a receipt need no sessions lock.
  On session start the existing sweep can remove receipt files and leftovers whose
  modification time is more than 30 days old. Old witness files
  and new receipts use different versions and file names so hooks running during an update
  cannot confuse them.
- Git's metadata gives the hook the before `HEAD` commit ID without another git process.
  If the ID is unknown or the before path list exceeds the path or byte limit, the receipt
  still supports comparison. It skips staged verification. An unchanged `HEAD` or a failed
  `diff-index --cached` also leaves the comparison to status codes. Without a matching
  receipt the hook can only set a fresh baseline.

## What this cannot do

- **`git reset --mixed HEAD~N` (plain `git reset HEAD~N`):** Leaves ` M`, ` D`, and `??`
  (`Y != ' '`). Proving those unchanged requires reading working-tree files (`git diff` plus
  `ls-tree`/`hash-object` for `??`), which can hit the 300 ms budget on large files and is left
  out of Choice A1.
- **Transitions on already-dirty paths (`" M" -> "M "`, `"M " -> " M"`, `" M" -> "MM"`):**
  `git add`, `git restore --staged`, or `git reset --soft` on a file that was already dirty in
  `before.Status` still changes its porcelain code and enters `changed`. This preserves existing
  renewal semantics (`TestReconciliationRespectsTheClaimLimit`) and avoids hashing potentially
  large dirty working-tree files.
- **Second consecutive `git reset --soft` changing an already-staged path's `X` code (for example
  `"M " -> "A "`):** Because the file was already present in `before.Status` before the second
  reset, it is not treated as newly appearing and remains conservative.
- **Reftable repositories and unborn `HEAD`:** `gitinfo.Find` returns an empty `HeadOID` for
  reftable `refs/heads/.invalid` placeholders and repositories with no commits yet; those degrade
  conservatively to existing D12 behaviour.
- **`git rm --cached f` and `git update-index --chmod=+x f`:** `git rm --cached` emits `D ` and
  `??` (`ParseStatus` keeps `"??"`, `Y == '?' != ' '`), and `--chmod=+x` changes the index mode
  (`100644 -> 100755`, so $I_{\text{after}} \neq H_{\text{before}}$). Both remain claimed because
  they stage a repository deletion or mode change.
- **`skip-worktree` / `assume-unchanged` entries:** Git hides those paths from `git status`
  regardless of working-tree edits; D12 cannot observe them.
- **Concurrent shell tools:** The hub keeps one baseline per session. A hook for either
  command can replace it while the other command runs. Without verified call IDs,
  overlapping commands also share one receipt. If a before hook never reaches the clear
  or the operating system refuses the removal, the shared slot can still contain the
  previous receipt. Git status cannot say who changed a file.
- **One-call `ReconcileSession` without an exact session record:** When `session_succession` is
  off, `fileMemory` stores only `generation` (not `execution_id`) prior to dispatch. If the
  hub expired or replaced the Execution between `before` and `after`, the hub either refuses
  with `lost` or finds no `ShellSnapshot` row for the new Execution and sets a fresh baseline
  without claiming.

## Verification

The implementation PR must cover:

1. **`internal/gitinfo`:**
   - `Find` exposes `HeadOID` for loose branch refs, `packed-refs`, detached `HEAD`, linked
     worktrees, unborn `HEAD` (`""`), and reftable (`""`).
   - `DiffIndexCached` runs `git --no-optional-locks diff-index --cached --raw --no-renames -z`,
     respects `WithStopper` cancellation, enforces its stdout cap, and handles filenames with
     spaces, leading hyphens, newlines, and renames.
   - Real-Git tests covering `git reset --soft HEAD~1` (modified, added, deleted, renamed,
     submodules), `git reset --soft` + `touch` (mtime-only), `git reset --soft` + real edit +
     `git add`, `git reset --soft` + unstaged edit (`MM`), `git cherry-pick -n`, `git rm`,
     `git mv`, `edit && git add`, and compound `edit && git commit && git reset --soft HEAD~2`,
     including under `core.autocrlf=true` on Windows.
2. **`internal/store` & `internal/hub`:**
   - `reconcileChanges` ignores only newly-appearing `Y == ' '` paths absent from `previous`
     (including `path.Clean` spelling mismatches such as `dir/` vs `dir`) and absent from
     `staged_changed`, while preserving full truthful `ShellSnapshot` / `ReducedShellSnapshot`,
     `revokeLeft`, `autoClaim`, and `unchangedPaths`.
   - Rejects `staged_verified` / `staged_changed` on `kind == "before"` and invalid paths in
     `staged_changed`.
   - Verifies reduced-scope submodule (`160000`) gitlink equivalence and mixed-version hub
     compatibility (`make compat`).
3. **`internal/hook`:**
   - Pre-dispatch invalidation: a timed-out or failing `before` clears any prior witness and
     leaves no stale witness on disk for `after`.
   - Receipt matching for client, session, worktree, Execution, generation, scope and
     verified call ID. Test taking a call's receipt only once and reading a shared receipt
     more than once, including behaviour under Windows sharing errors.
   - Zero extra git calls on the `HEAD`-unchanged fast path and on `git commit` / clean `git
     switch`.
   - 100% statement coverage (`make cov && make cov-check`), `make race`, `make lint`, and
     `make secrets`.
