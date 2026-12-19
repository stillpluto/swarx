# Swarx development and delivery guidelines

Swarx is a Go CLI, MCP server and local daemon. Consult the [design](DESIGN.md), [authorization policy](docs/policy.md) or [communication guide](docs/communication-results.md) when changing those contracts.

## Scope and verification

- Keep analysis and reviews read-only. Limit edits and service access to the user’s authorization. For changes, define the user-visible outcome and prefer the simplest existing workflow that meets it.
- Before writing code or tests, scan the [risk table](AGENT-LINT.md#risk-table). Read only matching cases as needed. Before delivery and each authorized commit, verify affected behavior through the closest practical caller. Report decisive evidence and material gaps briefly.
- Only when the user points out an error, [update the lint rules](AGENT-LINT.md#rule-updates) before finishing. For read-only tasks, report the proposed rule without editing files.
- Start with focused checks. For broad changes use `CGO_ENABLED=0 go vet ./...` and `CGO_ENABLED=0 go test -count=1 ./...`. For concurrency changes run `go test -count=1 -race` on affected packages.

## Runtime contracts

- Keep builds and tests working with CGO disabled. Use `modernc.org/sqlite`.
- All drivers support `self` and model discovery. Enforce global and project profiles, project and task allowlists, and conversation limits for discovery and execution. Without authorization only use `exec.LookPath`. Never probe catalogs during task creation or preview.
- Keep permission responses in memory and single-use. Reject destructive operations and Codex sandbox expansion. Drivers enforce local limits. Route unresolved decisions to the foreground lead.
- Persist numbered assignments before opening sessions. Scope boards, replay, evidence and verification to the round and worker instance. Status and board reads must preserve wait notifications.
- Verify a clean existing commit on isolated branches, a Git tree ID in shared checkouts, or an explicitly unversioned result outside Git. Submission never stages or commits. Discarding a candidate preserves its files and branch.

## Linear Git history

- Require explicit authorization for commits, pushes, history rewrites, merges, branch deletion and worktree removal. Keep `merge.ff` and `pull.ff` set to `only` locally. Expect `git rev-list --count --merges main` to return zero.
- When the user requests a merge without specifying a target branch, use local `main` without asking for confirmation.
- Require an exact verified SHA for every fast-forward merge. For an authorized merge into `main`, rebase divergent work only with rewrite authorization. Record and verify `verified_sha=$(git rev-parse HEAD)` in the task worktree. From clean `main`, confirm the branch still points to that SHA and `git rev-list --count --merges "main..$verified_sha"` is zero. Run `git merge --ff-only "$verified_sha"`. On drift, conflicts, dirty state or failure, stop and preserve the worktree and branch.

## Local delivery during development

After final validation of executable changes, the delivery agent runs `./install.sh` once from the verified worktree. Keep binaries outside the repository and retain the checkout backing the skill link. Client setup is opt-in.

Check `command -v swarx`, `swarx version` and `swarx doctor --json`. Confirm the installed path is active. Report stale daemons and let active tasks finish before restarting. For repeated dirty builds, verify changed behavior directly because build IDs can match.
