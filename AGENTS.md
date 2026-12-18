# Swarx development and delivery guidelines

Swarx uses Go for its local multi-agent runtime (single-binary CLI, MCP server, and `swarxd` local daemon). See the [design](DESIGN.md), [authorization and guardrails](docs/policy.md), and [communication guide](docs/communication-results.md) for the current architecture and behavior.

## Agent lint

Use [AGENT-LINT.md](AGENT-LINT.md) at both ends of a task—before writing code or tests to avoid known failure classes up front, and before delivery to falsify "looks right" conclusions. Each entry pairs the mistaken judgment behind a class of bugs with preventive rules and a concrete counterexample.

- **Before implementing or writing tests**, match the planned change against the trigger table in [AGENT-LINT.md](AGENT-LINT.md). Shape defaults, scope boundaries, state reversals, shared enforcement layers, instructions, and test fixtures from the applicable entries before writing code.
- **Before reporting a task as done, and again before each authorized commit**, run the falsification checks for every triggered entry and name the observable evidence (commands run, consumer-side runtime state, inverse-path outcomes) that distinguishes a working change from a broken one that still passes superficial checks. Mark non-applicable entries with a concrete reason; "looks right" is not a result. Report the outcome in one or two lines naming the entries that applied and their evidence, not a restatement of the checklist.
- For each default introduced or changed, check what happens when the caller omits the value. The choice must follow from the product contract, user configuration, or the current context. If a required choice cannot be determined, report the missing input before acting. Leave optional choices unset when appropriate. (L1)
- When a user or reviewer identifies an error, or you hit a pitfall yourself, upgrade the matching entry in [AGENT-LINT.md](AGENT-LINT.md) before finishing: abstract the mistaken judgment without leaking project-specific nouns into the rule body, add the red flags, preventive rule, and falsification check, and append the concrete case with links under the case index. Extend an existing entry rather than adding a new rule number when the lesson fits. Mark unknown causes explicitly and separate verified fixes from open work.

## Linear Git history

Keep `main` linear, including changes from agent worktrees. Every commit after the root must have exactly one parent.

- If a task branch has diverged, rebase it onto the current `main` under the Git authorization rules below.
- In the task worktree, record the tip with `verified_sha=$(git rev-parse HEAD)` and verify that commit.
- From `main`, confirm the task branch still points to `$verified_sha` and that `git rev-list --count --merges "main..$verified_sha"` returns `0`. Only then run `git merge --ff-only "$verified_sha"`. If either check or the fast-forward fails, preserve the branch and worktree for correction and fresh verification.
- In each checkout, set `git config --local merge.ff only` and `git config --local pull.ff only`. Check the history with `git rev-list --count --merges main`. The expected result is `0`.

## Local delivery during development

After executable changes to the CLI, daemon, or MCP server pass final validation, the agent responsible for final delivery installs the standalone `swarx` binary once from that same worktree. Users must be able to run the installed tool directly without `go run` or temporary development scripts.

1. Build and install `swarx` with `CGO_ENABLED=0`. Use `go env GOBIN` for the installation directory. If it is empty, use the `bin` directory of the first entry in `go env GOPATH`. Keep that directory on the `PATH` used by the CLI and its host applications.
2. Keep built binaries outside the repository.

### Install and verify

```bash
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
./install.sh
# Client integrations (skills, MCP) are configured on demand via `swarx setup <codex|agy|claude>`.

# Verify the installed binary and daemon diagnostics.
which swarx
swarx version
swarx doctor --json
```

## Build and test commands

```bash
# Static analysis with CGO disabled
CGO_ENABLED=0 go vet ./...

# Unit and automated end-to-end tests
CGO_ENABLED=0 go test -count=1 ./...

# Race detection across all packages
go test -count=1 -race ./...
```

## Architecture and safety requirements

- **CGO-free builds.** Use `modernc.org/sqlite` for SQLite. All packages, unit tests, and release builds must work with `CGO_ENABLED=0`.
- **Local CLI authorization.** All five drivers support `self` and model discovery. Apply global and project profiles, project and task allowlists, and narrower instructions from the current conversation to both scans and worker execution. Limit unauthorized discovery to `exec.LookPath`. Creating or previewing a task must not start a catalog probe.
- **User authorization.** Keep the scope of edits, commits, merges and service access in the original conversation. Use in-memory single-use permission responses, reject destructive operations and decline Codex sandbox expansion. Local drivers enforce their own execution limits. Route unresolved decisions through the foreground lead.
- **Collaboration.** Persist a numbered assignment before opening a session. Scope board, replay, evidence and verification to the current round and worker instance. Status and board reads must not consume wait notifications. Discarding a candidate preserves its files and branch.
- **Worktrees and merges.** Verify a clean existing commit on an isolated branch, a Git tree ID in a shared checkout, or a clearly unversioned result outside Git. Never stage or commit as a side effect of submission. Require explicit user authorization, an exact verified SHA and target branch before a fast-forward merge. Preserve work on drift, conflicts or a dirty checkout.
- **Git operations.** Committing, pushing, rewriting history, deleting branches and removing worktrees each require an explicit user instruction. Respect the repository's linear history rules.
