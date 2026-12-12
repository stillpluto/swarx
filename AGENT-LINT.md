# Agent lint

| Change | Check |
| --- | --- |
| A basic action also has a more advanced workflow | [L1](#l1-default-entry-points) |
| An action loads further items in a collection | [L1](#l1-default-entry-points) |
| A client reconnects, a logical record acquires a new process, or a test distinguishes revisions | [L3](#l3-reconnection-and-instance-identity) |

## L1 Default entry points

**Mistaken judgment.** A familiar label makes an advanced setup flow an appropriate default for a simpler action. Seeing an expected item label proves that an action loaded more items. A successful run with an explicit selection proves automatic discovery works. Finding a fallback launcher proves the next step is available. A scoped flag in the command line proves the receiver enforced that scope. Listing available options only looks up names.

**Red flags.** The first click or default invocation asks for an optional choice, creates a second kind of record, writes unexpected external configuration, or exposes controls for a workflow the user has not started. A check always supplies the value that ordinary callers omit, or assumes a false result must be present on the wire. Setup reports success based on a command lookup even when a later operation requires a different capability. An inventory command queries each installed provider to obtain live choices. Positional text can swallow a trailing option, a missing credential selects a more privileged role, or an older receiver ignores a new field. A pagination test assumes an item's position before inspecting the initial page, or treats a visible label as proof the next page finished loading.

**Prevention.** Match each action to the scope where it appears. A container-level action should not implicitly create a child. Keep advanced setup explicitly selectable. Gate individual features on their prerequisites while keeping access to shared controls wherever they have a use. When a guarantee applies to every item, enforce it at the shared lifecycle boundary. Before listing capabilities, check whether discovery launches programs and limit the selection to explicitly permitted providers. For automatic discovery, exercise the lookup and its resolved destination before checking an explicit selection. Distinguish finding a program, configuring it, and verifying the requested operation. Read optional response fields according to their declared omission semantics. Reject incomplete identity and unsupported scope before sending content. Apply visibility filters before page limits. Try an environment with only the fallback available and check what the next operation actually returns. For pagination tests, choose a target absent from the loaded initial page and wait for the new page's result before interacting with it.

**Falsification.** Start with empty storage, use the ordinary entry point, interact with the result, and inspect which records or external config files were created. Exercise the advanced path separately. Check which programs a discovery request starts. Misplace the option, omit one credential, and try a receiver without the capability. Verify no unscoped request leaves the caller. Inspect both matching and mismatched versions in the actual response. When a location moves, omit the selection and confirm the consumer gets the expected version after redirects.

### Cases

- After a repository rename, the [CLI installer](scripts/install-cli.sh) rejected the redirected latest release URL while installation by tag still worked. The [release check](scripts/verify-release.sh) now installs without a tag and checks the installed version, then exercises a pinned update with a bad digest.
- Installing or setting up a client integration via [setup](cmd/swarx/cmd_setup.go) links only the Skill (and registers Codex global MCP for `codex`) without modifying unrelated client hooks or overriding existing conflicting user configs, verified by [setup tests](cmd/swarx/cmd_setup_test.go).
- A trailing `--thread` after the [CLI](cmd/swarx/cmd_task.go) message could be parsed as public text. [CLI checks](cmd/swarx/cli_test.go) cover argument order, literal text and incomplete worker credentials. The [client](internal/client/client.go) checks daemon support before sending scoped content, with [wire tests](internal/client/client_test.go) for older daemons.
- An installation check indexed `daemon_stale` even though the [doctor response](cmd/swarx/cmd_doctor.go) omits false values. Check the live daemon and both build IDs alongside the optional flag, as in the [CLI diagnostics checks](cmd/swarx/cli_test.go).
- [Profile listing](cmd/swarx/cmd_profiles.go) requests model catalogs. An unrestricted listing triggered an offline Pi [probe](internal/acp/pi_driver.go) through a locally configured preset despite narrower session authorization. Use the [task allowlist](internal/profile/profile.go) or a direct permitted selection. This was an invocation mistake, the discovery behavior is unchanged.
- The [first-run installer](scripts/install-cli.sh) requires a local Codex adapter for [model discovery](internal/swarm/catalog.go). A machine with only `npx` can pass the [launcher lookup](internal/profile/profile.go) but cannot list Codex models. The preview identifies the missing adapter, and the [setup guide](INSTALL.md) checks the requested driver's model list separately.

## L3 Reconnection and instance identity

**Mistaken judgment.** Seeing old output or finding the same logical ID proves that the original process, selection, or authority survived. The current roster reconstructs the original audience of an older event.

**Red flags.** A new process inherits permission or authority solely because it occupies an old address. A delayed event changes the currently active state. A stored instance ID becomes a reusable name before delivery. A history, aggregate, or replay path bypasses the original routing decision. Removing a policy leaves its persisted candidate list in use as a delivery list. A fixture uses a truncated clock to distinguish successive revisions, or assumes a short-lived process will survive until the next sample.

**Prevention.** Keep the logical address distinct from the instance that owns live state. Bind authority and verification evidence to the intended instance or commit revision. Check the generation before resolving an instance to a name. Keep read access separate from notification and replay persisted routing decisions. Prevent new publications under retired policies without widening historical access. Give each distinct revision in a fixture a distinct identifier by construction.

**Falsification.** Verify that stale owners cannot mutate state after handoff or daemon restart, and that stale verification revisions are rejected. For a stale-revision check, first verify that the old and new identifiers differ, then submit the old one and check the rejection. Reuse the name, try both targeted and aggregate reads, and restart between publication and consumption. Restore a retired configuration whose eligible readers outnumber actual recipients, then test a new write and a historical read.

### Cases

- The [verification report test](internal/swarm/handoff_stall_test.go) exercises a stale submission. Forcing the former clock-based fixture to reuse a SHA reproduced a successful report for what the test assumed were distinct commits. The [worktree stub](internal/swarm/swarm_test.go) now allocates a sequence number for each anchor.
- The [lead ownership tests](internal/daemon/lead_owner_test.go) verify that task handoff fences stale leads across concurrent claims, long-polling waits, and daemon restarts.
- [Round isolation](internal/daemon/threads_test.go) checks a fresh same-name worker and stale credentials. [Workflow checks](internal/swarm/threads_test.go) cover stale clarification and verifier IDs, historical diffs, a verdict visible to its author, and a lead-routed submission replayed even when another verifier is present. See [delivery scope](internal/store/threads.go) and [replay](internal/swarm/coordinator.go).
- Old random routes persisted the pool of eligible readers. Removing selection alone would broadcast future messages to that pool. [Thread mutations](internal/swarm/threads.go) now reject writes to retired routes, and the [restart test](internal/swarm/threads_test.go) checks the original audience, frozen draft and close operation.
