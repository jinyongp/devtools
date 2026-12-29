# Local network contract

[Documentation index](README.md) · [Install and get started](../README.md)

This extends the port, process, and HTTP proxy contracts on macOS, Linux, WSL,
and native Windows. See the [Windows guide](windows.md) for target
versions, privilege handling, and unverified desktop behavior. WSL and native
Windows use separate stores, daemons, and CAs; Windows browsers connecting to
WSL have a separate [client trust and DNS boundary](wsl.md).

## Configuration

Projects use one versionless `devtools.toml`. Listener addresses belong to the
user registry and are not copied into project files.

| Field | Contract |
| --- | --- |
| `env_files` | Root array, default `[]`, paths relative to the configuration directory |
| `ports.NAME.port` | Existing preferred integer or environment expression; omitted/empty/0 environment result selects automatic allocation |
| `ports.NAME.strict` | Existing exact-port policy; incompatible with automatic allocation |
| `proxies.NAME.port` | Project port key |
| `proxies.NAME.host` | Complete hostname; existing reserved templates remain supported |
| `proxies.NAME.listener` | Listener name; omitted means `default`. A missing name is created as loopback HTTP on the first free port in 20201-20299 when the route is prepared |
| `proxies.NAME.dns` | `auto` by default, or `hosts` / `external` |
| `proxies.NAME.host_policy` | `rewrite` by default; `preserve` forwards the validated public authority |
| `bind.KEY.port` | Numeric binding, or loopback URL with `format = "url"` |
| `bind.KEY.proxy` | Route URL; excludes `port`, `format`, and `template` |
| `bind.KEY.template` | Existing template; excludes typed selectors |

Environment precedence is process environment, earlier files, then later files.
Missing files are ignored; invalid/unreadable files give sanitized file/line errors.
`${NAME}` requires a value; `${NAME:-fallback}` handles unset/empty values. Expansion
is one pass without shell execution. Dotenv files do not inject every value into
application environments. Reserved `${profile}`, `${instance.alias}`, and `${proxy}`
references retain their host-template meaning.

## Registry and identities

The registry is the only source of port numbers. Project backend numbers remain
Assignments; listener/origin/global backend numbers are Reservations. Both collections
share uniqueness under the registry lock. Reads and no-op transactions preserve
v1/v2/v3 bytes; the next changed transaction writes v4 atomically. V4 assignments
store only `instance_id`, `name`, and `port`. Instance metadata is joined for
in-memory/output views at the storage boundary. Older binaries reject v4, so all
writers sharing this registry must support v4 before a changed transaction. There
is no automatic downgrade; retaining a pre-upgrade private data backup is required
when rollback to an older binary is needed.

Validated reads build lookup indices for instances, assignments, reservations,
listeners, activations, and pins. These indices belong to one read snapshot and
are discarded before a transaction receives mutable slices. Validation and writes
share the 16 MiB registry limit; oversized writes fail before replacement.

Global `proxy add --global NAME PORT --host HOST` creates an exact backend reference
even if an external server is using the port. Project preferred integers retain
non-strict fallback/range behavior. Managed execution separately requires a free
port and runtime claim; it never adopts or kills an external server.

`RouteRef` is project `{profile, instance_id, proxy}` or global `{route_id UUID}`.
Deleting/recreating a global display name creates a new ID. Hosts owners, activation,
receipts, descriptors, exposure pins, bridge dispatch, and teardown use this identity.
Global routes never require synthetic profiles or instances.

## Listener, activation, and DNS

One daemon per data root owns named socket/generation groups. `default` names an
endpoint, not a TLS policy. Existing HTTP 20200 and `proxy start --port` retain their
meaning. HTTPS requires explicit `configure --https-address IP:PORT`. Configure
rejects running listeners. `start/status/stop/restart/logs --listener NAME` default
to `default`; explicit `--all` freezes its selected ID/generation set. Partial bind
failure and stop close only selected sockets/connections, including WebSockets.
A stop or teardown that leaves no running listener and no exposure pin also ends the
daemon, under the same operation lock that starts take. The next start launches a new one.

Activation precedence is disabled tombstone → explicit active → compatible implicit.
Existing default literal/reserved-template `.localhost` routes with assignments work
without `up`, including after v3 migration. `down` saves a tombstone; `up` clears it.
Restart and TOML removal/readdition preserve tombstones. Project declarations remain
TOML-owned; `add/rm/clear` mutate only globals. Environment-backed activation stores
resolved public fields and private source digests. Source changes need reactivation;
compatible literal routes retain hot reload when DNS preparation is already satisfied.

`dns=auto` leaves `.localhost` untouched and prepares owned loopback hosts entries for
other hosts. Start/up previews and applies expected-digest changes idempotently.
Wildcard listeners map local hostnames to the matching IPv4/IPv6 loopback address,
never to an unspecified address; specific remote listener addresses require external DNS.
Existing identical mappings require no write/elevation. A constrained helper obtains
TTY authentication. Noninteractive execution uses `sudo -n` and succeeds with an
existing authorization or permitting sudo policy; insufficient permissions return
`permission_required` without a password prompt. External mappings and symlinks are protected. Last-owner
removal and rollback affect only owned unused changes. Read-only commands and the
background daemon never write hosts or prompt for OS privileges.

## TLS and permissions

Explicit HTTPS preparation initializes missing private CA material and issues/renews
leaves. Read/status creates nothing. Corrupt/expired roots are preserved and reported,
never silently replaced. Export contains the public certificate/fingerprint only.
Server start requires valid TLS material and actual bind success. OS/browser trust
is separate client readiness: `not_trusted` does not block the server; clients can
supply the public CA. Trust/untrust are explicit CLI operations. On macOS, untrust
sets an explicit deny for the selected CA before deleting its keychain certificate.
The public deny record persists, preventing trust through a supplied or re-imported
copy; a later explicit trust replaces it. Other CA settings are preserved.
Low-port setup is
needed only when actual bind permissions require it, not merely because an intent
record is missing. Capability setup fixes the binary inode/digest and application
children do not inherit capabilities.
On macOS, unprivileged low ports require explicitly configured wildcard addresses;
specific low-port addresses still require privilege. Unshared routes retain their
loopback request guard. Configuration never silently broadens a bind address.
Darwin low-port availability probes disable address reuse on wildcard sockets to detect
occupied specific sockets without requiring privileged specific-address probes.

`--isolated-root PATH` / `DEVTOOLS_ISOLATED_ROOT` selects independent config/data/cache/
runtime and propagates to daemon/children. Explicit flags precede command names and
do not consume child argv. Isolated mode rejects shared hosts/trust/binary-capability
mutations before helpers run. It permits `.localhost`/external DNS and high-port TLS
with a supplied CA. Kernel ports and provider accounts remain shared resources.

## Execution and public environment queries

Protocol 12 makes `run`, `process start`, and `project up` prepare networking automatically
when selected serve keys match declared route port keys. No match or all routes explicitly
disabled keeps ordinary port execution. Auto excludes disabled routes before environment
expansion. `--proxy` requires a match across the batch and reactivates disabled routes;
`--no-proxy` and `--proxy=false` skip preparation without stopping existing networking.
Both flags together are invalid. Direct execution does not prepare proxies.
Candidate snapshots, union allocations, and all bindings
are checked in one temporary registry transition; binding failure saves nothing.
Later DNS/listener failure preserves assigned numbers for retry and rolls back only
new owned unused hosts/sockets. All children launch before readiness waits.

Proxy-mode batch restart prepares the entire candidate snapshot in the initiating CLI
before stopping any frozen original ID. All selected replacements launch before
readiness waits. Receipts preserve original/replacement IDs and launch/readiness phases;
retry does not stop successful replacements. Preparation recognizes original owned
claims. Partial sibling failure preserves successful siblings. Mixed batches use the
recorded per-child modes; all-legacy mode preserves existing order/fingerprints. No
missing command or unselected peer starts implicitly. Project down remains process-only.

Existing executions retain their effective snapshot mode. Switching an off execution
requires stop/start; restart and value auto-restart inherit it. New intent and selection
are frozen in extensible journal private data before child preparation. Legacy receipt
hashes and process/lease/receipt shapes remain unchanged. Old UUIDs keep old semantics.
Read-only queries, doctor and Dashboard app-only starts do not prepare networking;
network-on Dashboard restarts continue to require the initiating CLI.

`command env COMMAND` / `proxy env NAME [--global]` read public network values without
allocating, starting, initializing CA, or changing activation. Unresolved values are
pending. Inactive routes retain known URLs; listener/DNS/trust/upstream readiness is
separate. Profile vars/secrets, secret-derived templates, and full parent env are excluded.
Global foreground `proxy run --global NAME -- PROGRAM ARG...` needs no project/profile
and prepares the selected route's DNS/listener before exec, holding its exact backend
claim. It injects `PORT` plus peers' `DEVTOOLS_<SERVICE>_PORT/URL/ROUTE_URL`. Names normalize
uppercase/nonalphanumeric-to-underscore; collisions fail before launch. Generated keys
override parent values. Exit releases the claim; explicit down/rm controls route lifetime.

## Exposure, replay, and cleanup

`expose start NAME` selects project scope; `--global` selects global scope explicitly.
The state machine is preparing → starting → active → stopping → stopped;
`auth_required` / `recovery_required` keep ingress closed. Guard/pin precedes provider
start; application dispatch waits for committed public URL/identity. Cloudflared needs
auth or explicit no-auth. Provider installation/login remain external prerequisites.
Tailscale owns only its selected Serve handler. LAN exposes selected routes on an
explicitly reachable listener and does not claim automatic DNS advertisement.

| Event | Result |
| --- | --- |
| Identical UUID/auth/mode | Replay/resume the same identity/generation |
| UUID with changed auth/mode | `request_conflict` |
| Auth lost on daemon restart | Closed ingress, `auth_required`; completed replay does not restore auth |
| Source/pin mismatch or stop | Revoke generation and close only target HTTP/SSE/HTTP2/WS work |
| Provider teardown unconfirmed | Preserve reservation/pin and recoverable metadata |

Auth enters by stdin/private file and remains in daemon memory. A private host-local
HMAC commitment compares retries; raw auth/unkeyed password hashes/commitment keys are
absent from public status, logs, backup, and transfer. A loopback HTTP origin bridge
dispatches a fixed route and inherits its Host policy. `rewrite` uses the loopback
target Host; `preserve` uses the committed public authority, including its port.
Both supply public authority/scheme from the committed provider record. Forwarded request headers never
establish trust. Provider bridges skip local redirects. Source checks run per accepted request
and at most one second apart for streams, preserving other shared HTTP2 streams.
Each exposure owns its backend transport and reuses its connection pool. Revocation
cancels its work before closing its idle backend connections, including when stop
persistence or provider teardown fails. Shared Basic credentials are stripped;
explicit no-auth preserves application Authorization headers. Within each route
listing, source digests and read failures are reused per project, never across requests.
Request routing uses an immutable table keyed by listener and host, published
with the corresponding management list. The legacy handler can select across all
listeners. Duplicate matches remain unavailable, and global host conflicts remain
conflicts even across listeners. Acquiring a table still checks registry/project
identities and current activation sources on each request; no TTL skips these
checks. Management output is detached so a caller cannot mutate the routing table.

Host policy participates in activation/source identity and exposure pins. A policy
change revokes that generation's streams and conflicts with the old start UUID.
Default rewrite metadata is omitted to preserve existing storage/digest projections;
only preserve adds optional fields. Successfully stopped exposure records clear the
inactive pin's policy field so old strict readers can read the history after recovery.
Protocol 11 uses network control version 2; envelope 1 and registry v4 remain unchanged.
An older live daemon is rejected until an explicit `proxy restart --all`.
Restart affects all selected listeners and in-memory sharing auth; stop exposures first.
See [policy recovery and downgrade](proxy-compatibility.md#복구와-버전-전환).

Exposure identity calculation uses that listing's registry and source results,
preserving the persisted digest projection and hostname conflict checks. Inactive,
authority-mismatched, and unauthenticated requests are rejected before source I/O;
accepted requests still validate identity before forwarding. Listener groups also
own their backend pools and close them on stop, startup rollback, and daemon exit.
For LAN exposures published over HTTPS, plaintext ingress redirects to the committed
HTTPS authority before authentication, preserving the request path and query. LAN
forwarded scheme reflects the actual connection. Provider bridges remain HTTP on
loopback after upstream TLS termination and use the committed public scheme.

Lock order for normal network operations is UUID → sorted resource keys → registry.
Hosts operations take the parent request, child step, reference journal and physical
file locks in that order. Staged route cleanup can hold the registry proof while
checking and applying its hosts step. Provider and daemon IPC run outside that
registry lock. Journals precede side effects. Selected teardown preserves
shared CA/trust. Explicit `--all --remove-ca` rechecks surviving TLS listener/active/
pending/recovery references and confirms untrust before key deletion. Failure preserves
keys/recovery data. Inactive declarations alone do not permanently pin the CA. General
backup/transfer excludes host-local live resources.

## Hosts recovery and route availability

CLI protocol 26 exposes route-specific `dns_issue` and `proxy hosts status`.
Protocol 27 adds owner classification to that status and `proxy prune`, which removes
hosts mappings and activation records that no current route owns. Stored keys are
classified against current declarations without a storage schema change. Unread
locations and configurations are unconfirmed, so only named selection removes them,
and pinned or current routes are kept. Prune follows the preview, digest and journal
rules of teardown, and classifies each record again before every phase.
Teardown selects routes by the listener that serves them now; an activation record
selects a route only when its declaration no longer resolves.
`proxy hosts recover` reviews one pending change in a foreground terminal.
Automation uses `proxy hosts recover --apply DIGEST` with the request ID from
status. Runtime route resolution reads one hosts
image and checks that the reference journal agrees before and after the read.
Each route needs matching committed ownership and an unambiguous live mapping.
The mapping must also be unchanged by any pending transition. The affected routes
fail closed and independently verified routes remain eligible for HTTP and TLS.

Only the frozen request and step can implicitly resume a pending write. A separate
recovery UUID can explicitly confirm it against current file bytes, ownership,
data root and planned effect. An exact before image allows the saved write. An
exact after image allows a journal-only finalization. An external edit can be
preserved when exactly one of the committed and planned projections is proved.
Neither matching projection or both matching leaves the pending record in place.
Finalization-only approval is rechecked under the lock. A file restored to its
before image needs a new review before any OS write.

The permission helper locks the actual file across compare and publish. Unix
checks the pathname against the locked inode, including the in-place bind-mount
fallback. Windows uses a byte-range lock beyond the maximum read size and retains
its reparse, ACL, owner and publication checks. The invoking CLI verifies the
result, then publishes the reference journal. Permission transport errors can
leave an unknown outcome and require a fresh observation.

New route activation confirms current preparation and reports whether the request
changed a resource. Historical successful receipts still replay their saved data.
If down publishes its tombstone before hosts cleanup fails, diagnostics include the
effect and the remaining cleanup state. Teardown approval also binds the ordered
owner cleanup to the live file, including orphan owners in the selected scope.
Recover pending steps with the current version before downgrading to a strict older
reader.

Tailscale node metadata comes from the installed CLI. Serve configuration mutations
use LocalAPI GET ETags and conditional POST, preserving unknown/unselected fields.
The installed CLI resolves platform socket/credentials; those credentials remain in
memory. Missing conditional-update support or concurrent external changes fail closed.
Stop rechecks the exact owned root handler and preserves sibling paths and ports.

Actual Linux/macOS/WSL, Windows-browser, LAN-peer, and provider evidence is distinct
from injected-helper/unit tests and cross compilation; unexecuted checks stay pending.
