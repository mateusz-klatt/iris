# Historical Iris work recovered from macOS

These five tracked-file snapshots were recovered while checking the Intel Mac checkout before closing the release. They preserve alternate versions from December 11 and 12, 2026.

- The Git remote credentials snapshot predates the version merged in #715.
- The hidden-mail search and retry-window snapshots predate the attempts preserved in #785 for issues #676 and #677.
- The console snapshots predate the version of ADR 046 merged in #673.

The manifest records each original base, historical stash commit, reconstructed tree and patch SHA-256. I verified that applying each patch independently to its original base reconstructs the exact stored tree.

To inspect a snapshot, use a temporary worktree at the manifest's base commit. The patch passes the standard application check at that base.

```sh
git apply --check /path/to/snapshot.patch
```

The current implementation and release decisions are tracked in #777 and the linked issues.
