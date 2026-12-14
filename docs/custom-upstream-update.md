# Preserve custom behavior during upstream updates

## Protected baseline

Deployed custom source is committed as `e1c2513aa9e8b44286656c91d4fe63916f333d39`
on `origin/fix/cache-semantic-deploy`. Remote recovery tag:
`backup/custom-deployed-20261214`.

This baseline includes tier-auto routing, selective compatible fallback, affinity
and replay guards, capability detection, atomic combo budgets, lifecycle fixes,
and exact prompt-cache v3. Unfinished restart-safe pin persistence is excluded.

A backup tag preserves history; it does not prevent a bad merge from changing
behavior. Ancestry checks alone also cannot detect a later semantic regression.
The preservation script therefore combines ancestry, required-file checks, and
behavioral regression tests. Manual review remains mandatory.

## Safe update procedure

1. Stop if the working tree is dirty or a merge/rebase is already active. Never
   reset, abort, or overwrite someone else's unfinished merge to make an update
   proceed. Preserve a private local patch/archive before resolving it.
2. Fetch upstream without merging: `git fetch upstream`. Inspect the incoming
   commits and custom-sensitive files. Do not use `git pull upstream main` on a
   production/custom branch as an update shortcut.
3. Create a review branch/worktree from the current custom branch. Record a
   backup tag at its starting commit. Merge the reviewed upstream revision there;
   never resolve conflicts by blindly choosing all upstream or all local files.
4. Build the real frontend bundle, then run
   `bash scripts/check-custom-preservation.sh`. Run the complete project suite,
   lint, and any additional subsystem gates required by `AGENTS.md`. If custom
   assertions change, document which contract changed and its source of truth.
5. Review the diff and create a PR targeting `main` only from a clean
   `origin/main`-based branch. This deployed snapshot branch has historical
   divergence and is not automatically a suitable PR branch. Do not open a PR
   whose diff includes unrelated upstream history. Deploy only a verified merged
   artifact with checksum guard, backup, rollback, and live regression probes.

## Local protections

The shared local repository is configured with `pull.ff=only`,
`branch.main.rebase=false`, and `rerere.enabled=true`. These settings are local,
not automatically inherited by a new clone. They prevent automatic divergent
pull integration and retain conflict-resolution records; they do not protect
against explicit resets, force pushes, or an incorrect manual resolution.

For a new clone, apply these intentionally:

```sh
git config pull.ff only
git config branch.main.rebase false
git config rerere.enabled true
```

## Recovery

Inspect the recovery tag or create a separate worktree from it. Never force-reset
a dirty working tree. Credentials, databases, production configuration, generated
binaries, and private incident notes do not belong in source-control backups.

```sh
git fetch origin --tags
git worktree add ../9router-go-custom-recovery backup/custom-deployed-20261214
```

No mechanism here guarantees that arbitrary future upstream code is compatible.
A preservation failure blocks release until reviewed; it must not be silenced by
deleting regression tests or removing the baseline check.
