# Local protection and output

## Initialize once; reuse sessions

- Discover `schema vault status` and `schema vault init`; older builds may not support protection.
- `vault status` is passive. Public-only roots need no vault; protected-root value writes/execution require authentication even for a public profile. No-injection commands keep their behavior.
- Before the first secret, use one-time `vault init` with existing native protection, or explicitly choose `--backend passphrase` on a keyringless host. Isolated roots require passphrase protection.
- Do not install/start a keyring or silently switch backends.
- Native authentication UI is never shown by ordinary commands. A person's real terminal (text output, not an agent or CI) lets `vault unlock`/`vault init`/`vault rewrap` prompt by default; `--no-interactive` forbids it. Agents are never given that default, so they need `--interactive`, which opens a desktop OS prompt: run it only when the user is present, tell them first, and do not loop on it.
- Native authentication UI requires `vault unlock --interactive` from an agent. Bare `vault unlock` there forbids OS prompts and may fail with `key_interaction_required` (Linux) or `key_access_denied` with `details.reason: os_approval_required` (macOS); run the explicit interactive command in the user's desktop session. Passphrase vaults instead use hidden terminal input or explicit private-file/piped input; never put a passphrase in argv/env.
- Reuse a warm key session across commands/profiles. Do not initialize/unlock for every command.
- Manual lock survives daemon restart; passphrase sessions need explicit unlock after idle expiry. Metadata/diagnostics do not unlock or extend idle.
- Lock cannot revoke values already delivered to apps.

## Change existing protection

- Discover `schema vault rewrap` before use; vault support alone does not establish rewrap support. Read `vault status` and explicitly select both `--from-backend native|passphrase` and `--backend native|passphrase`.
- Rewrap protects the same root key; profile bytes and values stay the same. Protocol 23 generates an omitted request ID; keep it and pass it explicitly for an identical retry. Older schemas may require a caller-generated ID. A warm session does not replace original-protector authentication.
- Passphrases use hidden terminal input or `--current-passphrase-file/stdin` and `--new-passphrase-file/stdin`. Only one side can read stdin. Never use argv/env. Native sides accept no passphrase; an agent needs `--interactive` for the OS UI. Isolated roots allow passphrase on both sides only.
- After interruption preserve the original UUID, backend selections and target credentials. Inspect `item.rewrap`: before slot publication original credentials are also needed; afterward target authentication suffices even if the old file/OS item is gone. Routing metadata with `integrity_verified:false` is not authenticated intent.
- Same-native protection may authenticate and return `changed:false`. Replay preserves original `changed` and returns `replayed:true`.
- Rewrap invalidates cached keys and previous launch preparation but preserves manual lock. Explicitly unlock a locked passphrase target. It does not rotate provider credentials, restart apps, revoke delivered environments or invalidate old copies/independent backup passphrases.

## Recover without replacing authority

- `vault recover` completes interrupted storage transitions after explicit unlock; it verifies existing protection.
- Pending protection changes instead route to `vault rewrap` with the original UUID and target credentials. Follow the same-request remedy; do not substitute `init` or delete the slot.
- Do not delete key/catalog/recovery files or invent a replacement key.
- Unknown admission/launch stays unresolved until trustworthy recovery evidence exists; PID existence is insufficient.
- Profile transfer passphrases and local vault protection are independent. See [storage.md](storage.md).

## Output policy

- Discover `schema command run` for `output`, `stdout`, `stderr` support.
- `auto`: mask delivered secrets on new non-TTY streams; actual TTY streams are raw. A PTY does not establish a human viewer.
- `redacted`: mask even on TTY. `raw`: explicit exception; choose it only when the task needs it, such as binary output.
- Captured logs are masked before storage on supporting builds, even under raw policy. Historical logs may be unfiltered.
- Application files, network traffic, unknown/encoded tokens and alternate output paths remain outside filtering. Filtering is not isolation.
- Do not bypass redaction failures by silently falling back to raw.
- Stored value edits/lock do not remove an existing execution's masking patterns; retain them through output EOF.
