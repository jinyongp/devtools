---
name: devtools
description: Configure and run devtools-managed projects using existing commands, dynamic ports, environment values, servers, and local URLs. Use alongside implementation or debugging when devtools.toml exists and work involves setup, execution, port conflicts, or service connections, even when the request does not name devtools. Also use for requested devtools networking, task coordination, profile renames, and profile recovery. Unrelated source edits do not require devtools operations.
license: MIT
compatibility: Requires the devtools CLI in PATH and filesystem access to the target project and the user's devtools data directory.
---

# devtools

## Start with existing capabilities

1. Inspect project instructions and existing `devtools.toml` before changing setup or launch code.
2. Match the requested behavior to the table below. Read only the relevant reference.
3. Discover `schema version` with child environment `DEVTOOLS_FORMAT=json`. If its `global_options` advertises root-prefix format/json, use `devtools --format json version` and the same prefix for structured calls. Older builds keep their original argv. Then read the selected group's `--help` and command schema.
4. Reuse an existing command or change its declarations. Add wrapper code only for a confirmed capability gap or an explicit project requirement.
5. For changes, validate configuration and affected behavior. For inspection requests, keep operations read-only. Report what actually passed.

Use this skill alongside the source-work workflow. Do not create task records merely because a project uses devtools.

## Choose by requested behavior

| Request | Existing capability | Read |
| --- | --- | --- |
| Set up tools; add/change a launch or check command | `config`, `command`, `doctor` | [execution.md](references/execution.md) |
| Run once; keep a server alive; restart; wait for readiness | `command run`, `process`, `project` | [execution.md](references/execution.md) |
| Run a command on another computer over SSH; get its result after a lost connection | `[remote]`, `run --on`, `remote` | [remote.md](references/remote.md) |
| Pick a free port; avoid worktree collisions; pass ports or URLs to apps | `[ports.NAME]`, `port`, `serve`, `bind`, `${bind.NAME}` | [ports.md](references/ports.md) |
| Inject env values or secrets; reuse a subset; inspect changed input | `var`, `secret`, `env`, `bundle`, `values` | [values.md](references/values.md) |
| Pull values from Infisical or push them there | `values pull/push/status/unlink` | [values.md](references/values.md#share-values-with-an-external-provider) |
| Initialize/unlock/change local protection; fix protected execution | `vault` | [protection.md](references/protection.md) |
| Stable local domains; HTTPS; LAN/public sharing | `proxy`, `expose` | [network.md](references/network.md) |
| Claim/resume requested tasks; edit plans; record validation | `task`, workstreams | [tasks.md](references/tasks.md) |
| Rename or transfer profiles; back up, restore, or clean history | `profile`, `backup`, `cleanup` | [storage.md](references/storage.md) |
| Guard value mutations; deliver frozen values to an existing local runner | `values revision`, `values execution`, `values runner` | [automation.md](references/automation.md) |

- Windows/WSL execution, installation, shell or host changes: also read [platforms.md](references/platforms.md).
- JSON bodies, output parsing, replay or protocol compatibility: read [contracts.md](references/contracts.md).

## Discover the installed contract

- Protocol 15 adds `--format auto|text|json` before the command and `DEVTOOLS_FORMAT`. Auto uses text on ordinary terminals and JSON for known agents/pipes; detection is only a convenience. For stable parsing, select JSON explicitly after discovering support. Do not probe support by failing and retrying a mutation.
- Commands: `devtools <group> --help`, then `devtools schema <group> <command>`.
- TOML fields and binding forms: `devtools config schema`. Command schemas and configuration schemas serve different purposes.
- Existing setup: `project inspect`, `command list`, `command inspect NAME`; discover support before using newer `config inspect` or `command explain`.
- Missing support: inspect the error and installed version. Do not assume the current source or a published release matches the installed CLI.
- Missing CLI: verify the project's execution environment before diagnosing absence. Resolve authorized setup or report the gap; do not replace devtools with a wrapper merely because it was unavailable in one shell.
- Reuse contracts for the same build. Avoid `schema --all` unless reviewing the full catalog.
- On protocol 13 and later, syntax examples may contain placeholders. Follow `workflow` for
  real revisions/IDs and new UUID versus identical-input retry. `values execution
  status` accepts one execution ID or `--request-id`, never both.
- Protocol 23 collection queries use bounded pages and current views by default.
  Follow [navigation.md](references/navigation.md) for scope, history, filters,
  cursor/cache conditions, and ready versus missing-input recovery actions.
- Protocol 23 operation request IDs are optional in the CLI: omission generates
  one at execution and returns it. Query selectors still need an existing ID.
  Discover the installed writer schema; older builds may require explicit IDs.
- Protocol 24 named foreground runs share process inventory and authenticated
  stop/status/readiness control. Inspect `mode`, `control` and `cleanup` separately
  from readiness. `process list --mode foreground|managed` selects execution mode.
  Follow [execution.md](references/execution.md) for ownership and cleanup limits.
- Ordinary operation needs the installed CLI and these bundled references, not a separate devtools source checkout.
- Protocol 25 `project status NAME` combines service claims, OS TCP listeners and
  authenticated execution control. `complete: false` preserves available
  observations when storage or control inspection is blocked. Follow emitted
  actions; an OS PID or stored execution ID alone does not authorize a stop.
  Long CLI operations show shared text stderr progress, including updater waits.
  Prompts and foreground programs have exclusive terminal output until they finish.
  JSON and detected agents retain their existing output boundaries.

## Keep scope and state explicit

- Confirm the selected project/profile before project changes. Explicit `--profile` overrides tracked configuration.
- Same-profile worktrees share values and task history; processes and port assignments belong to execution locations.
- Keep `devtools.toml` versionless. Never add top-level `version` or `schema_version`.
- New CLI operations may omit `--request-id` when their schema permits it. Keep
  `data.request_id` or `error.details.target.request_id`; retry identical input with
  that ID explicitly. If the entire response could be lost, save an explicit UUID
  before execution. Inspect current state separately and retain bound recovery IDs.
- Refresh stale revisions/previews before a new decision. Stop blind retries on missing permissions, conflicting ownership or unknown execution outcomes.
- Keep secrets in stdin/private files. Omit task contexts, credentials and unfiltered historical logs from shared evidence.
- Remedies suggest actions; they do not authorize unrelated installation, host changes, external exposure or data replacement.
