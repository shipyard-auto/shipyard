# Shipyard — Context for Coding Agents

## What Is Shipyard

Shipyard is a standalone Go CLI for local automation and OS-integrated operations on Linux and macOS. It is intentionally local-first: no cloud account required, no background service mandatory for core features.

The binary is named `shipyard`. Install it once per machine and manage cron jobs, user services, structured logs, HTTP routing (fairway addon), and LLM agents (crew addon) from a single tool.

## Repository Layout

| Path | Role |
|------|------|
| `cmd/shipyard/main.go` | Binary entrypoint |
| `internal/cli/` | All command definitions (cobra) |
| `internal/cli/crew/` | `shipyard crew` subcommands |
| `internal/cron/` | Cron subsystem business logic |
| `internal/service/` | Service subsystem business logic |
| `internal/logs/` | Log subsystem business logic |
| `internal/ui/` | Terminal rendering and TUI wizards |
| `internal/fairwayctl/` | Fairway HTTP gateway control logic |
| `internal/crewctl/` | Crew addon control logic |
| `addons/fairway/` | Fairway HTTP gateway addon (own binary) |
| `addons/crew/` | Crew LLM agent addon (own binary) |
| `addons/comms/` | Comms messaging addon, stateless (own binary) |
| `addons/comms-whatsapp/` | WhatsApp linked-device daemon: local archive, policy-checked sending (own binary) |
| `manifest` | Release source of truth (`shipyard=`, `fairway=`, `crew=`, `comms=`, `comms-whatsapp=` lines) |

The repository is a **single Go module** (`go.mod` at the root). Each addon
is a separate binary inside it; the linker only pulls what a binary imports,
so heavy addon dependencies (whatsmeow, SQLite) never reach `shipyard`
itself. Addons still must not import each other's `internal/` packages.

## Local State

Shipyard stores all state under `~/.shipyard/`:

| File / Dir | Purpose |
|------------|---------|
| `~/.shipyard/install.json` | Installation metadata |
| `~/.shipyard/crons.json` | Shipyard-managed cron jobs |
| `~/.shipyard/services.json` | Shipyard-managed user services |
| `~/.shipyard/logs.json` | Logs subsystem config |
| `~/.shipyard/logs/` | JSONL log files per source |
| `~/.shipyard/fairway/` | Fairway addon state (`routes.json`; `clients.json` holds signed-route client secrets, 0600; `subscriptions.json` event webhooks) |
| `~/.shipyard/crew/` | Crew addon state and agent definitions |
| `~/.shipyard/crew/tools/` | Reusable tool definitions for crew agents |
| `~/.shipyard/comms/` | Comms channels and per-channel secrets |
| `~/.shipyard/comms/whatsapp/` | WhatsApp state. `accounts.json` lists the paired numbers (accounts); the first number lives at the root, others in `accounts/<id>/`, each with session keys, archive (SQLite, TTL-bound), `media/` attachments of watched chats (deleted with their message), member events of tracked groups (hashed), join request log (`joins` table), `config.json` and `run/status.json`. Shared at the root: `members.key` (0600), API token and routes, `run/wa.sock`, `run/daemon.lock` |

## Build and Test

```bash
# build the binary
GOTOOLCHAIN=go1.26.2 go build ./cmd/shipyard

# run all tests
GOTOOLCHAIN=go1.26.2 go test ./...

# test a specific subsystem
cd addons/fairway && GOTOOLCHAIN=go1.26.2 go test ./... -count=1
cd addons/crew    && GOTOOLCHAIN=go1.26.2 go test ./... -count=1
```

## Pre-PR checks

Run these locally before opening a PR. CI will run the same set and bounce
the PR if anything fails — saving you the round-trip is cheap insurance.

```bash
gofmt -w .                                        # format in-place
go vet ./...
golangci-lint run --timeout=5m                    # config in .golangci.yml
GOTOOLCHAIN=go1.26.2 go test ./... -race          # race detector matches CI
```

`golangci-lint` v2.x is required (matches `.golangci.yml` schema). On macOS
`brew install golangci-lint` ships the right version.

## CLI Reference

### Top-Level Commands

```
shipyard [command] [flags]
```

| Command | Purpose |
|---------|---------|
| `version` | Print the installed version, commit, and build date |
| `update` | Download and replace the binary with the latest release |
| `uninstall` | Remove the binary and `~/.shipyard/` directory |
| `cron` | Manage Shipyard-owned cron jobs |
| `service` | Manage Shipyard-owned user services |
| `logs` | Inspect structured local logs |
| `fairway` | Manage the shipyard-fairway HTTP gateway addon |
| `crew` | Manage the shipyard-crew LLM agent addon |
| `comms` | Manage the shipyard-comms messaging addon and its providers (`comms whatsapp`) |

---

### `shipyard version`

Print version, commit hash, and build date.

```bash
shipyard version
```

---

### `shipyard update`

Download the latest published release for this platform and replace the running binary. Any installed addons (`shipyard-fairway`, `shipyard-crew`, `shipyard-comms`, `shipyard-comms-whatsapp`) are reconciled in the same run. A fairway daemon that was running before the upgrade is started again afterwards; service-mode crew agents and the WhatsApp daemon keep the old binary until restarted, and the update prints the restart command for each.

```bash
shipyard update
```

---

### `shipyard uninstall`

Remove Shipyard completely. Deletes the binary and `~/.shipyard/`. Prompts for confirmation unless `--yes` is passed.

```bash
shipyard uninstall
shipyard uninstall --yes   # skip confirmation prompt
```

---

### `shipyard cron`

Create and manage cron jobs stored in `~/.shipyard/crons.json` and synchronized to the current user's crontab. Shipyard only touches jobs it created; external crontab entries are never modified.

#### `shipyard cron list`

List all Shipyard-managed cron jobs in a table.

```bash
shipyard cron list
shipyard cron list --json   # emit as JSON array
```

#### `shipyard cron show <id>`

Show full metadata for a single cron job.

```bash
shipyard cron show AB12CD
```

#### `shipyard cron add`

Create a new cron job. Provide fields via flags or load a JSON definition from disk.

```bash
shipyard cron add \
  --name "Backup" \
  --schedule "0 * * * *" \
  --command "/usr/local/bin/backup-home"

shipyard cron add --file ./backup-cron.json
```

Flags: `--name`, `--description`, `--schedule`, `--command`, `--enabled` (default `true`), `--file`.

#### `shipyard cron update <id>`

Update fields of an existing cron job.

```bash
shipyard cron update AB12CD --schedule "30 2 * * *"
shipyard cron update AB12CD --file ./updated.json
```

#### `shipyard cron enable <id>` / `disable <id>`

Toggle the enabled state of a cron job without deleting it.

```bash
shipyard cron enable  AB12CD
shipyard cron disable AB12CD
```

#### `shipyard cron run <id>`

Run a cron job immediately, outside of its schedule. Useful for testing.

```bash
shipyard cron run AB12CD
```

#### `shipyard cron delete <id>`

Remove a Shipyard cron job and the corresponding crontab entry.

```bash
shipyard cron delete AB12CD
```

#### `shipyard cron config`

Open the interactive full-screen TUI for cron management. Supports add, browse, update, enable/disable, run, and delete flows. Requires a real TTY; not suitable for scripts.

```bash
shipyard cron config
```

---

### `shipyard service`

Create and manage user-scoped services stored in `~/.shipyard/services.json` and projected into the platform service manager. Uses `systemd --user` on Linux and user `launchd` agents on macOS. Shipyard only manages services it created; external units are never touched.

#### `shipyard service list`

List all Shipyard-managed services with current runtime state.

```bash
shipyard service list
```

#### `shipyard service show <id>`

Show full metadata and runtime status for a service.

```bash
shipyard service show AB12CD
```

#### `shipyard service add`

Create a new managed service. Provide fields via flags or load a JSON definition.

```bash
shipyard service add \
  --name "My Worker" \
  --command "/usr/local/bin/my-worker"

shipyard service add --file ./worker.json
```

Flags: `--name`, `--description`, `--command`, `--working-dir`, `--env KEY=VAL` (repeatable), `--auto-restart`, `--enabled`, `--file`.

#### `shipyard service update <id>`

Update fields of an existing service.

```bash
shipyard service update AB12CD --command "/usr/local/bin/my-worker-v2"
```

#### `shipyard service delete <id>`

Stop, disable, and remove a Shipyard service and its unit file.

```bash
shipyard service delete AB12CD
```

#### `shipyard service enable <id>` / `disable <id>`

Enable or disable a service at boot without removing it.

```bash
shipyard service enable  AB12CD
shipyard service disable AB12CD
```

#### `shipyard service start <id>` / `stop <id>` / `restart <id>`

Control the running state of a service.

```bash
shipyard service start   AB12CD
shipyard service stop    AB12CD
shipyard service restart AB12CD
```

#### `shipyard service status <id>`

Display runtime state, PID, last exit code, and uptime.

```bash
shipyard service status AB12CD
```

#### `shipyard service config`

Open the interactive full-screen TUI for service management. Requires a real TTY.

```bash
shipyard service config
```

---

### `shipyard logs`

Inspect structured local logs stored in `~/.shipyard/logs/` as JSONL files. The log model is shared across subsystems (cron, service, future agent runtimes).

#### `shipyard logs list`

Show all known log sources with file count, total size, and newest file.

```bash
shipyard logs list
```

#### `shipyard logs show`

Print recent log entries. Reads every source by default; pass `--source` (repeatable) to narrow.

```bash
shipyard logs show
shipyard logs show --source crew --id <agent>
shipyard logs show --source fairway --source cron --since 1h
shipyard logs show --trace <trace-id>
shipyard logs show --level error
```

Flags: `--source` (repeatable, default = all known sources), `--trace`, `--id`, `--level`, `--since`, `--limit` (default `50`), `--json`.

#### `shipyard logs tail`

Stream live log entries as they are written. Press `Ctrl+C` to stop. Same
filters as `show`.

```bash
shipyard logs tail
shipyard logs tail --source crew --id <agent>
shipyard logs tail --trace <trace-id>
```

Flags: `--source` (repeatable), `--trace`, `--id`, `--level`, `--json`.

#### `shipyard logs prune`

Delete log files older than the configured retention period. Reports deleted file count and freed bytes.

```bash
shipyard logs prune
```

#### `shipyard logs config`

Show or update logs configuration. When run interactively without extra arguments, opens a TUI control panel. For scripting, use the `set` subcommand.

```bash
shipyard logs config                         # TUI (requires TTY)
shipyard logs config set retention-days 30   # non-interactive
```

---

### `shipyard fairway`

Manage the shipyard-fairway HTTP gateway addon. Fairway is a separate daemon that exposes HTTP routes and forwards requests to crew agents, shell commands, or upstream URLs.

#### `shipyard fairway install`

Download and install the fairway daemon for this platform, register it as a Shipyard service and start it. If the start fails, the install is kept and the command exits non-zero with the `shipyard service start <id>` to run.

```bash
shipyard fairway install
shipyard fairway install --version 1.2.3   # pin to a specific version
shipyard fairway install --force           # reinstall even if already present
```

#### `shipyard fairway uninstall`

Stop and remove the fairway daemon.

```bash
shipyard fairway uninstall
```

#### `shipyard fairway status`

Show daemon state, installed version, bound address, and connected routes.

```bash
shipyard fairway status
```

#### `shipyard fairway stats`

Show request statistics from the running daemon.

```bash
shipyard fairway stats
shipyard fairway stats --json
shipyard fairway stats --by-route
shipyard fairway stats --by-status
```

#### `shipyard fairway logs`

Inspect fairway access and event logs.

```bash
shipyard fairway logs show
shipyard fairway logs tail
```

#### `shipyard fairway route`

Manage HTTP routes registered in the daemon.

```bash
shipyard fairway route list
shipyard fairway route add --path /hook --action crew.run --target my-agent
shipyard fairway route delete /hook
```

#### `shipyard fairway client` (signed routes)

Fairway is the only network-facing component, and external systems call it
through **signed routes**: `route add --auth signed --scope <scope>`. A client
(an external system) gets an id, a secret (shown once) and scopes.

```bash
shipyard fairway client add promo-manager --scope whatsapp.read --scope events.subscribe:whatsapp.message
shipyard fairway client list | rotate <id> | scopes <id> --scope … | disable <id> | enable <id> | rm <id>
shipyard fairway client sign --client <id> --secret-file f --url http://127.0.0.1:9876/x --body '{}' --curl
shipyard fairway route add --path /api/x --auth signed --scope whatsapp.read --action http.forward --url …
```

- Signing (Shipyard v1, `internal/signing`, shared by fairway, the CLI and
  addons): HMAC-SHA256 over `v1
METHOD
path
rawquery
ts
nonce
sha256(body)`
  in `X-Shipyard-Client|Timestamp|Nonce|Signature`; ±5 min clock window,
  nonce replay cache, constant-time compare; unknown and mis-signed requests
  get identical answers. `TestKnownVector` pins a vector for other languages.
- Scopes are opaque `<name>[:<resource>]` strings with `*` globs. A
  resource with `/` is hierarchical: only a grant with the same number of
  segments covers it, glob per segment (`*` never crosses `/`); flat grants
  (no resource, `:*`) never do. Fairway only
  checks the route's scope name (and resource, if the route pins one); it
  forwards the client's scopes to the service, which narrows by resource.
  **Never add domain flags (chats, jobs…) to fairway** — resources stay opaque.
- Identity reaches the service as `X-Shipyard-Client-Id`/`-Scopes` headers
  (http.forward) or `SHIPYARD_CLIENT_ID`/`SHIPYARD_CLIENT_SCOPES` env vars
  (subprocess actions); copies arriving from outside are stripped.
- Secrets live in `~/.shipyard/fairway/clients.json` (0600), never in
  `routes.json`.

#### `shipyard fairway subscription` (events → signed webhooks)

Local producers publish events to fairway (`POST /_shipyard/v1/events`,
loopback only: `{topic, scope?, source?, id?, data}`); fairway delivers each
one, as a webhook signed with the subscriber's own secret, to subscriptions of
its topic whose client holds `events.subscribe:<topic>` **and** the event's
scope (re-checked per delivery).

```bash
shipyard fairway subscription add promo-manager --topic whatsapp.message --url http://127.0.0.1:9100/hooks/wa
shipyard fairway subscription list [--client c] | test <id> | rm <id>
```

- Clients may self-manage with signed requests: `GET|POST
  /_shipyard/v1/subscriptions`, `DELETE /_shipyard/v1/subscriptions/{id}`.
  `/_shipyard/*` and `/_health` are reserved: user routes cannot use them.
- Webhook = event JSON + v1 signature headers + `X-Shipyard-Event-Id|Topic`,
  `X-Shipyard-Delivery-Attempt`. At-least-once while fairway runs (retries
  2s/10s/30s/2m/5m on network errors, 5xx, 408, 429); in-memory queue, so
  consumers recover through the producer's query API. Dedupe by event id.
- https only, except http to loopback (`--allow-http` is admin-only).
- Producers declare the scope an event needs (e.g. `whatsapp.read:<chat>`),
  plus optional alternatives in `scope_any` (holding any one is enough);
  fairway stays domain-agnostic. Deleting a client deletes its subscriptions.

#### `shipyard fairway config`

Open the interactive TUI for fairway route management. Requires a real TTY and a running daemon.

```bash
shipyard fairway config
```

---

### `shipyard crew`

Manage the shipyard-crew LLM agent addon. Crew lets you define, run, and monitor LLM-backed agents that automate tasks. Agents are defined as YAML files under `~/.shipyard/crew/<name>/`.

#### `shipyard crew install`

Download and install the crew daemon binary.

```bash
shipyard crew install
```

#### `shipyard crew uninstall`

Remove the crew daemon binary and associated state.

```bash
shipyard crew uninstall
```

#### `shipyard crew version`

Print the installed crew addon version.

```bash
shipyard crew version
```

#### `shipyard crew hire <name>`

Scaffold a new agent definition under `~/.shipyard/crew/<name>/`. Creates `agent.yaml` and `prompt.md`.

```bash
shipyard crew hire my-agent
shipyard crew hire my-agent --backend anthropic_api   # use Anthropic API directly
shipyard crew hire my-agent --mode service            # run as a persistent service
shipyard crew hire my-agent --force                   # overwrite existing scaffold
```

Flags: `--backend` (`cli` | `anthropic_api`, default `cli`), `--mode` (`on-demand` | `service`, default `on-demand`), `--force`.

#### `shipyard crew fire <name>`

Remove an agent definition and stop it if it is running as a service.

```bash
shipyard crew fire my-agent
```

#### `shipyard crew apply [name]`

Reconcile agent definitions with the running crew daemon. Without a name, reconciles all agents.

```bash
shipyard crew apply
shipyard crew apply my-agent
shipyard crew apply --dry-run   # show what would change without applying
shipyard crew apply --json      # machine-readable output
```

#### `shipyard crew list`

List all defined crew agents with backend, mode, triggers, and current state.

```bash
shipyard crew list
shipyard crew list --json
```

#### `shipyard crew run <name>`

Invoke an on-demand agent and stream its output. Sends stdin to the agent if provided.

```bash
shipyard crew run my-agent
echo "summarize this" | shipyard crew run my-agent
```

#### `shipyard crew logs [name]`

Show or tail log output from crew agents.

```bash
shipyard crew logs
shipyard crew logs my-agent
shipyard crew logs my-agent --tail
```

#### `shipyard crew session`

Inspect and reset the stored conversations of a `conversation.mode: stateful`
agent. State lives in `~/.shipyard/crew/<agent>/sessions.json` (cli backend) or
`~/.shipyard/crew/<agent>/sessions/` (anthropic_api backend).

```bash
shipyard crew session list my-agent
shipyard crew session list my-agent --json
shipyard crew session clear my-agent 987654321   # one conversation key
shipyard crew session clear my-agent --yes       # every key
```

`list` prints the key, the external session id, how long since the last run
touched it, and the time left before `conversation.ttl` discards it. For
`anthropic_api` agents the transcripts are named by a hash of the key, so rows
report the hash instead of the plaintext key; `clear <key>` still works, since
the hash is derived from the key.

`clear` clears Shipyard's side of the link only — the transcript the external
CLI keeps for that session (under `~/.claude`) is left in place and simply stops
being referenced. A key held by a run in flight is skipped and reported rather
than yanked mid-run (exit code 2).

#### `shipyard crew tool`

Manage the reusable tool library available to crew agents. Tools live in `~/.shipyard/crew/tools/<name>.yaml`.

```bash
shipyard crew tool list
shipyard crew tool show my-tool
shipyard crew tool add --name my-tool --protocol exec --command '["curl", "-s", "https://example.com"]'
shipyard crew tool rm my-tool
```

`--protocol` is `exec` (shell command) or `http` (HTTP request).

#### Built-in tools (`builtin_tools`)

A `backend: cli` agent runs with `--permission-mode bypassPermissions`, so by
default it also holds every built-in tool of the host CLI (Bash, Edit, Write,
WebFetch) besides what it declares. `builtin_tools: []` in `agent.yaml` removes
them (`--tools=` plus `--strict-mcp-config`); `[Read, Grep]` keeps a subset;
absent keeps all. Agents that act on the user's behalf should set it.

---

### `shipyard comms`

Messaging transport. `shipyard-comms` is stateless (channels, credentials,
`send`); providers that need a persistent connection run as their own binary
and are reached over a local socket — the comms family is coupled by
contract, not code.

```bash
shipyard comms install | update | uninstall [--purge]   # purge keeps provider state (comms/whatsapp/)
shipyard comms channel add --type telegram|whatsapp --name <n> [...]
shipyard comms send --channel <n> --to <recipient> --text "…" [--idempotency-key K]
```

#### `shipyard comms whatsapp`

The WhatsApp provider (`shipyard-comms-whatsapp`): a linked-device daemon with
a TTL-bound archive of watched chats, inbound delivery to fairway and
policy-checked sending of text and files (allowlist, prior conversation, rate
limits, pause; `send --file`, API `media` + `/v1/upload`), and group
membership analytics (`group info` counts, `members track` events with
HMAC-hashed members, scope `whatsapp.members`, which never grants message
reads), and the number's own participation in groups (`group preview|join|leave`
by invite link: opt-in `allow-joins`, `limits.joins` 3/1d, `join-interval`
10m, pause; states `joined|pending|already_member`; catalog updated from
`events.JoinedGroup`/own leave; topic `whatsapp.group.self`; scope
`whatsapp.join`, which never grants reads. No crew tool for joining, by design).
Several numbers run in one installation as **accounts** (`accounts
add|default|rename|label|remove`, `pair --account <id>`): one daemon, one
connection per account, failures isolated; the global `--account` flag (CLI),
`account` param (socket) or body field (API, `"*"` on chats/messages/
groups/events) picks one, default = the default account. Scopes name it,
`whatsapp.read:<account>/<chat>`; flat scopes cover the default account only.
Channels bind one with `comms channel add --type whatsapp --account <id>`.
Design: `docs/comms/whatsapp-design.md` §18; addon `help multi-account`.
install/update/uninstall are handled by the core; everything else passes
through to the addon, whose `help` is the full reference (written for agents):

```bash
shipyard comms whatsapp install
shipyard comms whatsapp pair            # QR, or --phone for a code
shipyard comms whatsapp help            # overview; help <command|topic>
shipyard comms whatsapp send "Vini" --text "oi" --idempotency-key K
shipyard comms whatsapp --account n2 status
shipyard comms whatsapp group join https://chat.whatsapp.com/<code> --json
```

Addon exit codes are preserved through the passthrough (e.g. 3 = send or
join refused by policy).

External systems integrate through fairway (signed requests, webhooks for
new messages, cursor catch-up, media, sending): the contract lives in
[`addons/comms-whatsapp/INTEGRATION.md`](addons/comms-whatsapp/INTEGRATION.md).
Keep it in sync when the API changes.

---

## Conversation lifecycle (stateful agents)

A stateful agent keeps one session per conversation key, so a chat resumes
where it left off. The key is a template rendered against the trigger payload;
`internal/crew/template` supports dotted paths into the decoded JSON body
(`{{input.message.chat.id}}`), and JSON numbers render without exponent
notation so large chat ids survive as keys.

```yaml
conversation:
  mode: stateful
  key: "{{input.message.chat.id}}"
  key_fallback: terminal   # optional; absent = missing fields fail the run
  ttl: 8h                  # optional; absent = sessions never expire
  lock_wait: 5m            # optional; default 5m
```

- **`ttl` measures inactivity, not session age.** Every run restarts the clock,
  so `ttl: 24h` on an agent used daily never expires. For "a fresh session each
  day", pick a window shorter than the shortest natural idle gap (8h–12h for a
  human-facing chat, so the overnight pause resets it).
- **`key_fallback`** only covers payloads that lack the referenced fields (a
  terminal run of a chat-keyed agent). A malformed template still fails the run:
  `template.ErrMissingValue` is what separates the two.
- **Per-key serialization.** Each run holds an exclusive flock on
  `<agent dir>/locks/<hash16(key)>.lock` across load → run → save, so two
  concurrent runs cannot resume the same session and fork it. The lock is taken
  *before* the concurrency-pool slot, otherwise waiters could starve the pool
  they need the holder to free. A waiter that exceeds `lock_wait` fails with a
  "busy" error instead of forking.
- **`sessions.json` format.** Rows are `{session_id, updated_at}`. The legacy
  shape (key → bare id string) is still read: such rows inherit the file mtime
  as their last-use stamp and are rewritten in the new shape on the next save.

---

## Logs subsystem (schema v2)

All four sources (`cron`, `service`, `fairway`, `crew`) write through `internal/logs` (a `log/slog` handler) to `~/.shipyard/logs/<source>/YYYY-MM-DD.jsonl`. One JSONL line per event, flat snake_case keys — no nested groups.

Required fields on every line: `ts`, `level`, `source`, `event`, `message`, `hostname`, `pid`, `service_version`. Optional fields are domain-specific (`trace_id`, `entity_id`, `entity_name`, `duration_ms`, `error`, `http_method`, `http_path`, `http_status`, `route_action`, `route_target`, `tool_name`, `tokens_input/output`, …). Event names and attribute keys live as constants in `internal/logs/events.go` — use those constants, never string literals.

Trace correlation flows via `context.Context`. The fairway HTTP middleware reads `X-Trace-Id` (or generates one), stores it via `internal/logs/trace.WithID`, and the slog handler injects it on every record. Downstream calls (`crew.run`, `cron run`) inherit the trace through ctx, so a single request shows up across HTTP, runner, and tool-call lines under the same `trace_id`.

Reading: `shipyard logs show|tail` reads all sources by default; filter with `--source`, `--trace`, `--id`, `--level`, `--since`, `--limit`. `shipyard fairway logs` and `shipyard crew logs <name>` are thin aliases that preset `--source`. Add `--json` to emit raw JSONL instead of pretty output.

Sampling is plumbed (`logs.Options.Sampler`) but disabled by default; production keeps every record.

## Continuous Integration

PRs run [`.github/workflows/ci.yml`](.github/workflows/ci.yml):

- **lint job** — `gofmt -l` (fail on any unformatted file), `go vet ./...`,
  `golangci-lint run` (v2.x, config in [`.golangci.yml`](.golangci.yml)).
- **test job** — matrix `ubuntu-latest + macos-latest`, full suite with
  `-race -coverprofile=coverage.out -covermode=atomic`. Coverage uploaded
  to Codecov from the ubuntu run.

Branch protection on `main` requires all three checks (Lint, Test ubuntu,
Test macOS) to be green and the PR branch to be up to date before merge.
Direct push, force-push and deletion of `main` are blocked.

`.golangci.yml` enables a deliberately conservative starting set
(`govet`, `ineffassign`, `bodyclose`). Other linters (`errcheck`,
`staticcheck`, `unused`, `errorlint`, `revive`, `misspell`) are listed in
the config as deferred, each with the rough count of pre-existing
findings to triage before flipping them on. Enable them incrementally
with a focused cleanup PR per linter.

Release workflows (`shipyard-release.yml`, `fairway-release.yml`,
`crew-release.yml`) fire on push to `main`, gated on the corresponding
line in `manifest` having changed. Each release publishes artifacts and
runs a post-publish smoke matrix that installs from the published
artifact on ubuntu + macOS.

## Test invariants (do not remove silently)

These patterns exist because of CI-specific concerns; an agent that
"simplifies" them will break the pipeline.

- [`internal/ui/tui/fairwaywiz/fairwaywiz_snapshot_test.go`](internal/ui/tui/fairwaywiz/fairwaywiz_snapshot_test.go)
  carries `//go:build !race`. The bubbletea event loop races with key
  input under the race detector — a test-framework artifact, not a
  production bug. **Do not remove the build tag.** If the file is
  renamed, the tag must move with it.
- [`addons/crew/internal/crew/daemon/daemon_test.go`](addons/crew/internal/crew/daemon/daemon_test.go):
  `TestRunPoolFullReturnsErrorWhenConcurrentRequestExceedsCapacity`
  waits on a marker file the slow backend touches, not on
  `time.Sleep`. **Do not replace with a sleep.** The marker-file
  synchronization is what makes the test deterministic under parallel
  suite load and `-race` overhead in CI.

## Architecture Rules

- Keep business logic in `internal/`; keep `cmd/` thin.
- OS boundaries (crontab, systemd, launchd) belong in subsystem packages, not in CLI handlers.
- The CLI must not import `addons/*/internal/`; communicate with addons via subprocess contracts and JSON-RPC sockets.
- Shipyard only manages state it created. Never modify external crontab entries, units, or agents automatically.
- Prefer structured local state (`~/.shipyard/*.json`) over hidden side effects.
- Bumping version fields in `manifest` from code is allowed **only** as part of the tech-debt protocol in [docs/protocolos/debito-tecnico.md](docs/protocolos/debito-tecnico.md) (step 8: bump goes in its own `chore: bump <componente> to <versão>` commit, separate from the code commit, following the subsystem-to-field mapping documented there). Outside that protocol, manifest bumps remain a manual human step.
- Doc-only and CI-only PRs do **not** bump `manifest` — they ship no binary changes.
- Never touch `.github/workflows/`, `.github/actions/`, or `.golangci.yml` unless the task is explicitly about CI / tooling.

## Tech-debt workflow

Active backlog lives in `docs/debitos-tecnicos.md`. When attacking an item, agents follow the protocol in [docs/protocolos/debito-tecnico.md](docs/protocolos/debito-tecnico.md) — propose a candidate, wait for approval, diagnose before coding, validate, commit code, then bump manifest in a separate commit per the rules above.

## Comunicação em linguagem de produto

Quando o humano pedir explicação "em linguagem de produto", "pra time de
produto", "mais clara", "menos técnica" ou "explica de novo", responda neste
formato:

1. **Analogia concreta** do mundo real que carregue a intuição do sistema
   (ex: "o Fairway é a portaria de um prédio") — sem citar arquivo, função
   ou flag.
2. **O problema dentro da analogia** antes de aterrissar no técnico.
3. **A regra exata em prosa**, uma ou duas frases, ainda sem nomes de
   função.
4. **Antes/depois pro usuário final** em bullets curtos, focados em
   experiência observável (comandos, output), não em implementação.
5. **Zero jargão escondido** — sem nomes de pacote, struct, sigla interna.
   Detalhe técnico só se o humano pedir depois.

Em modo técnico padrão (revisão de código, plano de implementação, debug),
seguir conciso e direto como sempre.
