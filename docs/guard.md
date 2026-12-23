# Cooperative checks

`iris guard install` installs a pre-commit checkpoint for the current repository.
Git resolves the hooks directory, including linked worktrees and `core.hooksPath`. On Windows the
command refuses a checkout whose path has a name ending in a dot or a space, because Git for Windows
doesn't work there and could name another checkout's hooks.
An existing hook is saved as `pre-commit.iris-original` and runs after a successful
Iris check. `iris guard remove` restores it; removal refuses to discard edited hooks.
No hook is installed automatically. The hook runs the `iris` recorded at install, then `iris`
from Git's PATH if that path is gone. With neither it prints `Iris guard: iris not found; commit
not checked` and allows the commit, so an uninstalled iris cannot block commits. A hook written
by an earlier version, which found iris only on PATH and failed with 127 without it, is upgraded
by the next `iris guard install`; hooks Iris did not write are kept as the chained original.

Without the guard, an edit made through a shell past someone else's claim is only warned about
and can reach a commit. So a session that starts in a repository without the guard is told so
once, in the SessionStart context, and asked to suggest `iris guard install` to the user. The
model is never told to install it, because `.git/hooks` belongs to the user. Subagents are not
told again. To hide the note for one repository, run `git config iris.guardHint false`. The check
runs inside the hook's deadline, so it starts no git process. It reads the repository's own
`config` for `core.hooksPath` and that setting, and then the one hook file. A `core.hooksPath`
set only in the global or system Git config is not seen, so the note can appear even though a
guard is installed; the setting above hides it. `iris doctor` reports the guard of the repository
it runs in, using the hooks path that Git itself resolves: installed, not installed, or another
pre-commit hook without Iris. A missing guard does not fail doctor.

`iris guard check` reads literal staged paths, including names such as `app/[slug]/page.tsx`,
both ends of renames and deletions. When a staged name cannot be compared by Iris (such as a
backslash or a leading drive prefix like `a:1.txt`), Iris still checks every usable staged path,
blocks any conflict among them, and names the unchecked paths on standard error. Against an older
hub that refuses the whole list, the guard retries with the usable subset and prints the same
warning for the skipped names.
During a merge or a cherry-pick, it reads `MERGE_HEAD` (every head of an octopus merge) or
`CHERRY_PICK_HEAD` from the worktree's git directory. It then checks only staged paths whose
content differs from HEAD's and from every incoming commit's. A path that equals an incoming
version is that side's content, staged only because the merge brought it in. A path resolved to
new content, or changed on both sides and kept as this side has it, is checked. A revert is
checked as an ordinary commit: reverting someone's commit changes their files.

The guard skips claims made in the committing checkout. Under the default `repository` policy, it
warns and allows an ordinary commit when every remaining overlap is an automatic claim in a
different, known worktree on a different, known branch. It reads the committing worktree's own HEAD
at commit time and compares it with the branch last observed in the checkout where the claim was
made. Iris observes it at each prompt, edit and shell command of a session there, and when a session
claims a file there from another checkout. A switch it has not seen yet, such as one in your own
terminal or one whose hook did not reach the hub, can make the guard allow or refuse by the previous
branch. Explicit claims, unknown worktree identities, and equal or missing branch names still lead
to refusal outside the same-checkout exemption. Names that differ only in case count as equal. When
a hook or an explicit claim names a checkout whose identity could not be read, the branch there
becomes unknown, except for a shell command in the session's own checkout. Without that identity,
Iris knows the checkout only by its path, so it misses claims recorded under another path to it,
such as a symlink. A claim that has no checkout identity itself still leads to refusal outside that
exemption, and keeps its last known branch only for the message. A detached HEAD has no branch. The
guard applies the existing refusal to checked paths during an observed merge or cherry-pick.

Under the `worktree` opt-in, an automatic claim in a different, known worktree is advisory
regardless of branch. The warning names the holder and branch and says “This commit is allowed.
These edits can still conflict at rebase or merge.” Two branches can still diverge on the same
file. Under `repository`, the edit hook still checks and claims paths across the repository.

A refusal names the holder's checkout and the claim's own expiry.

> Iris: web/src/App.tsx is held by claude-home-iris (branch feat/claims, worktree /home/a/iris on home-wsl) (auto claim).
> The claim expires at 2026-11-27T14:32:00Z and may end sooner if the holder stops renewing.

A claim without a time limit is shown as having no fixed expiry. An unreachable hub produces a
warning and allows the commit. `git commit --no-verify` bypasses this cooperative hook. The
guard cannot prevent arbitrary writes or resolve a conflict.

In a hub conflict response, `claim_expires_at` gives the claim's own expiry, or `null` when
it has no fixed expiry. The existing `expires_at` gives the earlier of that expiry, when set,
and the holder's current lease or recovery deadline. When the lease deadline comes first,
renewal can move `expires_at` later, up to `claim_expires_at` when set. Reattaching before a
recovery deadline replaces it with a lease deadline. When the claim's own expiry comes first,
the claim expires then even if the holder keeps renewing its lease. A claim with no fixed
expiry can last as long as the holder keeps its Execution live. A successful touch can
extend an automatic claim's own expiry.

The guard displays the hub's message, so it also works with older hubs that omit
`claim_expires_at` and use the earlier wording.

The guard identifies the committing checkout, not the session that started `git commit`.
An active session keeps its Execution and mailbox when its hooks run in another worktree,
but the guard still compares that checkout with the holder's recorded worktree. It therefore
can refuse even that session's own claim from another checkout. The refusal explains this
possibility conditionally and gives the exact fence to release: if the claim is yours, call
the `release` MCP tool with `{"fence":12}` (using the number shown) from the holding session,
then retry the commit. This releases only that claim; a prefix claim covers its entire prefix.
For another session's claim, message the named holder with `send`, or ask the human to resolve it.

Allowing a claimed session identity would require proof the guard does not have. Inherited or
copied session environment variables and Execution handles cannot establish who started Git.
Session memory records a generation for a named session. MCP binding provides attribution
(D6); it cannot supply that missing proof. The guard cannot distinguish an own-session commit
in another checkout from another session's commit there. It also cannot attribute commits among
sessions sharing one host/worktree; their claims are all skipped. Iris does not isolate agents
running as the same OS user (D13).

On clients with shell pre/post hooks, Iris records porcelain status before the shell
and compares the post-tool status with that hub-stored snapshot, within 300 ms.
Post-tool failures also reconcile because a failed shell can have written files.
A changed path that no other Execution holds is then claimed automatically for this session, for
10 minutes, as an edit tool's path would have been; one held elsewhere is reported, not taken.
Warnings use the client's context output. Multiple live Executions in the same
host/worktree suppress attribution and warnings. Non-shell tools do not scan status.

This detects changes and cannot undo them. Without a prior snapshot, the first post
hook establishes a baseline. A file rewritten while retaining the same porcelain
status cannot be distinguished from its previous state. Ignored files do not appear
in Git status. The hub skips unusable status paths, such as a filename with a backslash or a
leading drive prefix, and still records the baseline (empty when every path is unusable) and
compares the usable paths. Skipped names are reported in the reconcile response and counted in
`hook-observed.log` for `iris doctor`. Timeouts, large status output and hub failures leave the tool usable.
