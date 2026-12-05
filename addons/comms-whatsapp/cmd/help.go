package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/shipyard-auto/shipyard/addons/comms-whatsapp/internal/app"
	"github.com/shipyard-auto/shipyard/addons/comms-whatsapp/internal/wa"
)

// The help system is written for two readers: a person at a terminal and,
// just as much, a coding agent that runs `help` to learn how to drive this
// binary without other context. So help is complete rather than terse:
// every command documents what it does, what it changes, its flags (taken
// from the real FlagSet, so they never drift) and examples; topics cover the
// cross-cutting rules.

// ProgEnv lets a wrapper announce how users invoke this binary. The core
// CLI sets it to "shipyard comms whatsapp" when passing a command through,
// so help never tells anyone to run a command that does not exist.
const ProgEnv = "SHIPYARD_PROG"

func progName() string {
	if p := strings.TrimSpace(os.Getenv(ProgEnv)); p != "" {
		return p
	}
	return filepath.Base(os.Args[0])
}

type cmdDoc struct {
	name     string
	group    string
	usage    string // after the program name
	summary  string // one line, for the overview
	details  string // full description: behaviour, side effects, caveats
	examples []string
}

var groups = []string{"Setup", "Daemon", "Archive", "Receiving", "Groups", "Sending", "Agents", "External systems"}

var cmdDocs = []cmdDoc{
	{
		name: "accounts", group: "Setup",
		usage:   "accounts [list] [--json] | add <id> [--label L] | default <id> | rename <id> <new-id> | label <id> <label> | remove <id> [--purge]",
		summary: "list, add and remove the numbers (accounts) of this installation",
		details: `One installation runs several paired numbers side by side, each an account
with its own id (a lower-case letter, then up to 15 letters or digits:
principal, n2). Every other command acts on one account: the one named with
the global --account flag, or the default account. See 'help multi-account' for
what each account keeps to itself and what the installation shares.

  list      id, label, phone, connection state and last message of each
            account (* marks the default). Reads files; works with the daemon
            down. --json emits the same as an array.
  add       registers an empty account (directory accounts/<id>). Pair it
            next with 'pair --account <id>'; the running daemon picks it up
            without a restart.
  default   the account used when none is named. Scopes without an account
            (whatsapp.read:<chat>) follow the default, so changing it changes
            what those clients reach.
  rename    changes the id; files stay where they are.
  label     a free display name ("Número 2").
  remove    disconnects the account and unregisters it, leaving its files
            (add it again with the same id to reuse them). --purge also
            unlinks the device from the phone and deletes its session,
            archive and media. The default account can only be removed last.

Adding, pairing or removing one account never restarts the others.
The number paired before accounts existed is the account "default", kept in
the addon root; rename it ('accounts rename default principal') if you like.`,
		examples: []string{"accounts", "accounts add n2 --label \"Número 2\"", "pair --account n2 --phone +5511988887777",
			"accounts default principal", "accounts rename default principal", "accounts remove n2 --purge", "--account n2 status"},
	},
	{
		name: "pair", group: "Setup",
		usage:   "pair [--phone +5511999999999] [--force]",
		summary: "link this machine to a WhatsApp account as a companion device",
		details: `Links this machine under "Linked devices" on the phone, like WhatsApp Web.
Without --phone a QR code is printed in the terminal; scan it from WhatsApp →
Settings → Linked devices → Link a device. With --phone an 8-character code is
printed instead, to type on the phone under "Link with phone number instead"
(useful on a headless server).

After linking it stays connected ~45s to catalogue chat names (contacts,
groups, initial history sync) and then exits. Nothing is archived yet: watch
chats afterwards. Must not run while the daemon runs (both need the session
lock); with several accounts, pair each with --account <id>, and the running
daemon starts it once linked. Fails if a session exists unless --force, which
discards the local keys (the daemon lets go of that account first); the old
device must then be removed on the phone by hand.

Pairing by passkey is not supported; if WhatsApp asks for it, pair by QR.`,
		examples: []string{"pair", "pair --phone +55 11 99999-9999"},
	},
	{
		name: "logout", group: "Setup",
		usage:   "logout [--local]",
		summary: "unlink the device and delete the local session keys",
		details: `Tells WhatsApp to remove this linked device, then deletes session.db. The
archive (archive.db) is kept and still expires by TTL. --local skips telling
WhatsApp (for offline machines): only the local keys go, and the device must
be removed on the phone. With the daemon running, it disconnects only this
account first; the others stay connected.`,
		examples: []string{"logout", "logout --local"},
	},
	{
		name: "config", group: "Setup",
		usage:   "config [show] | config set <key> <value>",
		summary: "show or change settings (TTL, send limits, typing delay)",
		details: `Shows config.json as JSON, or changes one key. The daemon re-reads the file on
every send, so changes apply without a restart.

Keys:
  device-name     name shown under "Linked devices" (next pairing only)
  default-ttl     retention for watched chats without their own TTL (1h-90d)
  limit-per-chat  max sends to each contact, "<count>/<window>" (default 6/10m)
  limit-per-group max sends to each group (default 20/1h)
  limit-global    max sends across all chats (default 60/1h)
  allow-groups    true/false: permit sending to allowlisted groups (default false)
  max-chars       longest accepted message (1-4096)
  humanize        true/false: show "typing…" before each send
  fairway-addr    host:port for inbound deliveries (default: from fairway)
  include-own     true/false: also deliver messages the account itself sent
  publish-events  shortcut for the publish list: true (= watched), false/off,
                  watched or '*' (prefer 'publish add|rm')
  api-addr        loopback host:port of the query API, or "off" (prefer 'api')
  media-download  kinds whose files are downloaded in watched chats, comma-
                  separated from image,audio,video,file,sticker, or "off"
                  (default image,audio,video,file)
  media-max-size  skip larger files: 25MB, 512KB… (default 25MB, max 100MB)
  media-send-max-size  largest file send --file / the API accept (default
                  16MB, max 100MB)
  members-ttl     retention of member events of tracked groups (default 90d,
                  1h-90d; read at daemon start)
  allow-joins     true/false: permit joining groups by invite link (default
                  false; see 'help group')
  limit-joins     max group join requests, "<count>/<window>" (default 3/1d)
  join-interval   minimum time between two join requests (default 10m, 1m-1d)

Pausing is not a key: use pause / resume.`,
		examples: []string{"config", "config set default-ttl 7d", "config set allow-groups true", "config set allow-joins true",
			"config set media-download image,audio", "config set media-max-size 50MB"},
	},
	{
		name: "serve", group: "Daemon",
		usage:   "serve",
		summary: "run the daemon (normally under shipyard service, not by hand)",
		details: `Runs the long-lived daemon for every account: holds one WhatsApp connection
per paired account (a WebSocket with keepalive pings; no polling), archives
messages of watched chats, records per-chat activity, prunes expired messages
hourly, writes each account's status.json every 30s and serves the shared
control socket run/wa.sock — the only way to send — and the query API.

Each account fails and recovers on its own: a logout, a ban or another client
taking over one session leaves the others connected. A logged-out account
waits for a new pairing; other failures retry with backoff (15s up to 10m).
Accounts added, paired or removed are picked up within seconds, no restart.
With no paired account the daemon waits for one.

Exit codes: 0 clean stop, 10 another daemon already runs, 30 runtime error.
Run it under the service manager with auto-restart.`,
		examples: []string{
			"serve",
			`shipyard service add --name whatsapp --auto-restart --command "$(command -v shipyard-comms-whatsapp) serve"`,
		},
	},
	{
		name: "status", group: "Daemon",
		usage:   "status [--json]",
		summary: "pairing, daemon state, archive and sending summary",
		details: `Reads status.json, session.db and archive.db; never talks to the daemon and
never creates files. Reports: paired account, whether the daemon is running and
connected (a stale heartbeat counts as not running), archive counts, default
TTL, allowlisted chats, sends in the last hour and whether sending is paused.
A daemon state of temporary_ban means WhatsApp suspended the account: stop all
automation.

With several accounts and no --account, every account is shown, one block
each (--json: an array of reports). In JSON, account_id is the account and
account its phone number (kept for scripts that predate accounts).`,
		examples: []string{"status", "status --json", "--account n2 status"},
	},
	{
		name: "chats", group: "Archive",
		usage:   "chats [--search q] [--watched] [--json]",
		summary: "list known chats (name, kind, watched, TTL, allowlist, JID)",
		details: `Lists the chat catalog: saved contacts with WhatsApp, joined groups and the
self chat, refreshed on every daemon connect. --search matches name or JID,
ignoring case and accents ("familia" finds "Família"). Names come from the
phone's address book first, then the profile name, then the number.`,
		examples: []string{"chats --search vini", "chats --watched", "chats --json"},
	},
	{
		name: "watch", group: "Archive",
		usage:   "watch <chat> [--ttl 7d]",
		summary: "start archiving a chat's messages (from now on)",
		details: `Turns archiving on for a chat. Only messages received after this are stored;
the initial history sync is never archived. --ttl sets this chat's retention
(1h-90d); without it the config default applies. <chat> is a JID, a name
(case/accent-insensitive; ambiguous names list the candidates) or a phone
number, which adds the chat to the catalog if missing.`,
		examples: []string{`watch "Família" --ttl 7d`, "watch 120363408656714802@g.us"},
	},
	{
		name: "unwatch", group: "Archive",
		usage:   "unwatch <chat>",
		summary: "stop archiving a chat and delete its archived messages",
		details: `Turns archiving off and deletes every archived message of the chat. The chat
stays in the catalog.`,
		examples: []string{`unwatch "Família"`},
	},
	{
		name: "history", group: "Archive",
		usage:   "history <chat> [--since 24h] [--limit 200] [--json]",
		summary: "print archived messages of a watched chat, oldest first",
		details: `Prints messages of a watched chat within --since (e.g. 2h, 3d), keeping the
newest --limit (0 = no limit). Media appears as [image] / [audio] / … plus the
caption and the downloaded file's path, or why there is none (see 'help
media'). Messages sent by Shipyard carry via_shipyard=true in JSON; media
messages carry a "media" object (status, mime_type, size, path, …).`,
		examples: []string{`history "Família" --since 2h`, "history 120363@g.us --limit 50 --json"},
	},
	{
		name: "route", group: "Receiving",
		usage:   "route list [--json] | route set <chat|default> <path> | route rm <chat|default>",
		summary: "deliver received messages of a chat to a fairway route",
		details: `Makes the daemon POST each new message received in a chat to fairway, so an
agent can react (reply, summarize, alert). 'default' catches every chat without
its own route. The payload is a comms Message envelope (see 'help receiving');
fairway passes it to the route's action, typically crew.run.

Create the fairway route as async so the daemon gets 202 at once:
  shipyard fairway route add --path /wa/vini --auth local-only     --action crew.run --target <agent> --async

Routing is independent of watch: a routed chat is delivered whether or not it
is archived. Messages the account sends itself are skipped unless
'config set include-own true'. Changes apply live, without a restart.`,
		examples: []string{`route set "Vini Eduqo" /wa/vini`, "route set default /wa/inbox", "route list", `route rm "Vini Eduqo"`},
	},
	{
		name: "api", group: "External systems",
		usage:   "api [status] [--json] | api enable [--addr 127.0.0.1:9877] [--prefix /api/whatsapp] | api disable | api rotate-token",
		summary: "let signed external systems read and send through fairway",
		details: `Serves a small API so another system (on this machine or elsewhere) can read
the archive and send messages through fairway, limited to the chats it was
granted.

  client --signed request--> fairway route (auth signed, scope whatsapp.read
         or whatsapp.send) --http.forward + API token--> daemon API on loopback

enable  sets api_addr (loopback only), creates the API token (api.token, 0600)
        and writes one fairway route definition per endpoint under api-routes/,
        then prints the commands to register them. Restart the daemon after the
        first enable; the API is read at start.
disable turns it off (restart to apply) and lists the routes to delete.
rotate-token replaces the token and rewrites the route files; re-add the
        routes in fairway (the old token stops working at once).

Fairway authenticates the client and forwards its id and scopes; the daemon
enforces the chat: whatsapp.read:<chat jid> / whatsapp.send:<chat jid> for
one chat, a glob such as whatsapp.read:120363*@g.us, or the bare scope (or
":*") for all. Only watched chats have messages (see 'watch').

POST <prefix>/messages  body (all optional):
  {"chat":"<jid|name|phone>", "since":"24h|7d|<RFC 3339>",
   "after":"<next_cursor>", "limit":100}           (limit 1-500)
  → {"messages":[<comms Message envelope>…], "next_cursor":"…", "has_more":false}
  Messages come in archive arrival order (a history sync can add old ones
  late). Keep next_cursor and send it as "after" next time; it advances even
  when no message was visible to you. Page until has_more is false. Without
  "chat" you get every chat you may read. The envelope is the same as routes
  and events deliver (see 'help receiving'); ids are stable, so dedupe on id.
POST <prefix>/chats  body (optional): {"search":"promo", "kind":"group",
  "watched_only":true}  → {"chats":[{"jid","name","kind","watched",…}]}
POST <prefix>/send  (scope whatsapp.send:<chat>)
  {"chat":"<jid|name|phone>", "text":"…", "idempotency_key":"promo-123",
   "dry_run":false, "media":{…}?, "link_preview":{…}?}
  → {"msg_id","kind","chat","chat_name","sent_at","duplicate"}
  media attaches a file, with text as its caption (see 'help media'):
    {"data":"<base64, up to 2 MiB>"}  or  {"upload_id":"up_…"} (below),
    plus optional "mime_type", "file_name" (documents), "voice_note".
  link_preview shows a card for a link of the text (not with media):
    {"url":"<as it appears in text>", "title"?, "description"?,
     "image"?:{"data"|"upload_id", "mime_type"?}}  — JPEG/PNG. The daemon
    never fetches the URL: the card shows exactly what you pass.
  The scope is the client's permission; every rule of 'help sending' still
  applies on top (allowlist, allow-groups, limits, pause, humanize), so the
  owner keeps the last word. Always pass an idempotency_key: a retry with
  the same key returns the first result (duplicate=true) instead of sending
  twice. Keys are per client. Refusals carry the refusal code:
  400 invalid/too_long, 403 not_allowed/groups_disabled, 409 no_history,
  429 rate_limited (+ Retry-After header and retry_after_seconds), 503
  paused/not_connected, 502 send_failed. Each send is recorded with the
  client id ('sent --client <id>'). A send takes a few seconds with humanize.
POST <prefix>/limits  (scope whatsapp.send)  {"chat":"<jid>"} optional
  → the 'limits' report: configured limits, live usage and, for the chat,
  can_send_now / blockers / retry_after_seconds. Check before a broadcast.
POST <prefix>/media  (scope whatsapp.read:<chat>)
  {"chat":"<jid|name|phone>", "id":"<message id>", "offset":0}
  → {"chat","id","mime_type","file_name","size","sha256","offset","length",
     "eof","data":"<base64>"}
  Returns up to 2 MiB of the attachment per call; while eof is false, call
  again with offset = offset + length, then check sha256 over the whole
  file. Envelopes with metadata.media_status "stored" have a file; others
  answer 404 media_skipped / media_failed, or 409 media_pending (retry in a
  few seconds). 404 no_media: the message is not archived (see 'help media').
POST <prefix>/upload  (scope whatsapp.send)  for files over 2 MiB
  {"offset":0, "data":"<base64 chunk, up to 2 MiB>"}  → {"upload_id","size",
  "sha256","expires_at"}; then {"upload_id":"up_…", "offset":<size>,
  "data":"…"} per chunk (409 offset_mismatch tells the size to resume
  from). Send it with media.upload_id — as many times as needed, e.g. one
  image to several groups. An upload belongs to its client and expires an
  hour after its last chunk; at most 10 open per client.

Errors: {"error":{"code":"…","message":"…"}} with 400 invalid/ambiguous,
401 (token; fairway misconfigured), 403 forbidden (chat not in your scopes —
also returned for chats that do not exist, unless you may read every chat),
404 unknown_chat / no_media / media_*, 405, 503.

Typical first sync, then catch-up after downtime:
  {"since":"7d"} → page with "after" until has_more=false → store next_cursor
  later: {"after":"<stored cursor>"}
Pair it with 'publish add' for live delivery: events are the fast path,
the cursor is how a consumer recovers what it missed.

Group membership (scope whatsapp.members:<group jid>, which grants no
message access — and whatsapp.read grants no membership access):
POST <prefix>/groups/info  {"chat":"<jid|name>"}
  → {"jid","name","participants","admins","self_is_admin","fetched_at",
     "cached"}  (see 'help group': cached 10 min, one fetch per minute per
  group; 429 rate_limited + Retry-After when it cannot answer yet, 409
  not_in_group, 400 not_a_group, 502 fetch_failed)
POST <prefix>/groups/events  body (all optional):
  {"chat":"<jid|name>", "since":"7d", "after":"<next_cursor>", "limit":100}
  → {"events":[<member event, see 'help members'>…], "next_cursor":"…",
     "has_more":false}
  Same cursor rules as /messages; only tracked groups have events.

Joining and leaving groups (scope whatsapp.join; grants no message or
membership access — reading a joined group still needs whatsapp.read):
POST <prefix>/groups/invite  {"invite":"https://chat.whatsapp.com/<code>"}
  → {"jid","name","participants","approval_required","announce",
     "community","already_member","fetched_at","cached"}
POST <prefix>/groups/join    {"invite":"…"}
  → {"state":"joined|pending|already_member","jid","name","participants",
     "approval_required"}
  invite and join need whatsapp.join on every group (bare scope or ":*").
POST <prefix>/groups/leave   {"chat":"<jid|name>"}
  → {"state":"left|already_left","jid","name","stopped_watch",
     "stopped_tracking"}   needs whatsapp.join:<group jid> (or the bare scope)
  Refusals: 403 joins_disabled, 400 invite_invalid/not_a_group, 410
  invite_revoked, 429 rate_limited + Retry-After, 503 paused/not_connected,
  502 join_failed/leave_failed/fetch_failed. See 'help group'.`,
		examples: []string{"api enable", "api", "api enable --addr 127.0.0.1:9877 --prefix /api/whatsapp", "api rotate-token", "api disable"},
	},
	{
		name: "sent", group: "Sending",
		usage:   "sent [--since 24h] [--client ID|local] [--limit 100] [--json]",
		summary: "show the send audit log: what went out, where, and who asked",
		details: `Lists messages the daemon sent, newest first, from the audit log that also
drives the rate limits (kept 30 days). BY is the fairway client that asked
through the API ('help api'), or "local" for the CLI and crew tools. KEY is
the idempotency key (API keys are prefixed with "<client>/"). Text is not
stored in the log; for watched chats it is in 'history'.`,
		examples: []string{"sent", "sent --since 7d --client promo-manager", "sent --client local --json"},
	},
	{
		name: "publish", group: "Receiving",
		usage:   "publish list [--json] | publish add <chat|watched|*> | publish rm <chat|watched|*>",
		summary: "choose which chats' messages become events for external systems",
		details: `Selects the chats whose new messages the daemon publishes to fairway's
events API (topic whatsapp.message, scope whatsapp.read:<chat jid>), where
signed webhook subscribers receive them (see 'help receiving', 'help api').
Nothing outside the selection reaches fairway at all, so it carries no
traffic (and logs nothing) nobody may consume.

  watched   every watched chat, following watch/unwatch — the usual choice:
            'watch' then decides what is monitored and what is published
  <chat>    one chat by name, phone or JID, watched or not
  *         every chat the account is in

An empty list publishes nothing (the default). Messages the account sends
itself are left out unless 'config set include-own true' — keep it off
when external systems post through this number, or their own posts come
back to them. Changes apply live, without a restart. A subscriber still
needs whatsapp.read for a chat to receive it: publishing is the daemon's
filter, scopes are fairway's.`,
		examples: []string{"publish add watched", `publish add "Herói da Promo #1213"`, "publish list", "publish rm watched", "publish add '*'"},
	},
	{
		name: "group", group: "Groups",
		usage:   "group info <group> | group preview <link|code> | group join <link|code> | group leave <group> [--refresh] [--json]",
		summary: "group counts; inspect an invite, join by link, leave",
		details: `info <group>
Asks WhatsApp's servers for the group's metadata through the running daemon
and prints counts only — the member list and numbers are never shown:

  {"jid","name","participants","admins","self_is_admin","fetched_at","cached"}

admins counts admins and the owner. Answers are cached for 10 minutes and a
group is fetched at most once a minute, whoever asks (this command or POST
<prefix>/groups/info): polling WhatsApp would look like a bot. --refresh skips
the cache but not the one-minute pace; within it the cached answer comes back
with "cached":true. If the last fetch failed and a minute has not passed, the
answer is an error with the seconds to wait. Needs the daemon and a group the
account belongs to. Over time, member events ('members') say who came and
went between counts.

preview <link|code>
Resolves an invite (https://chat.whatsapp.com/<code>, or the code) without
joining: {"jid","name","participants","approval_required","announce",
"community","already_member","fetched_at","cached"}. Counts only. Cached 10
minutes per invite, asked at most once a minute (an invalid or revoked answer
is repeated within that minute). A read: allow-joins and pause do not apply.

join <link|code>
Joins the group behind the invite. The daemon checks, in order (the first
failure wins; only step 5 asks WhatsApp anything — a read — and the join
request itself goes out only after every check passed):

  1. not an invite link or code                                 invite_invalid
  2. allow-joins is off ('config set allow-joins true')         joins_disabled
  3. paused                                                     paused
  4. not connected                                              not_connected
  5. invite unknown / revoked (lookup, cached as in preview)    invite_invalid / invite_revoked
  6. the invite is a community (parent group)                   not_a_group
  7. already a member → state already_member, nothing sent      —
  8. a request sent in the last 24h still waits → pending       —
  9. over limit-joins (default 3/1d) or within join-interval    rate_limited
     (default 10m) of the last request
  10. WhatsApp refused (group full, banned…)                    join_failed

Success is one of: joined (a member now; the group is in 'chats' at once and
'watch' works), pending (the group needs an admin's approval; the request
waits, and approval shows up as a whatsapp.group.self "joined" event —
WhatsApp does not report rejections), already_member. pending counts against
the limit; already_member and refusals do not; a join_failed request starts
join-interval but does not count. Joining does not watch: run 'watch <jid>'
next. Exit code 0 for every success, 3 for a refusal.

leave <group>
Leaves the group (JID, name or phone). Pause applies; allow-joins and the
join limits do not. state is left, or already_left when the account was not a
member (nothing sent). Watching and member tracking of the group stop; what
was archived stays and expires with its TTL. Rejoining does not resume them.

Every change of the account's own participation — this command, the API,
the phone, an admin adding or removing it, an approved request — updates
the catalog at once (left groups carry left_at in 'chats --json') and is
published to fairway as topic whatsapp.group.self, scope
whatsapp.join:<group jid>:
  {"schema_version":1, "id":"evt_wa_gs_…", "ts", "chat_jid", "chat_name",
   "action":"joined|left|removed|request_sent", "via":"invite_link|added|null"}
Each change is published once (dedupe on id). Changes made while the daemon
was off are reconciled into the catalog on connect but not published.
Invites are credentials: they are never stored, and logs carry only a short
prefix and a keyed hash.`,
		examples: []string{`group info "Fisgou Descontos #12"`, "group info 120363431473592108@g.us --json", "group info <group> --refresh",
			"group preview https://chat.whatsapp.com/AbCdEfGhIjKlMnOpQrStUv --json", "group join https://chat.whatsapp.com/AbCdEfGhIjKlMnOpQrStUv",
			`group leave "Ofertas do Zé" --json`},
	},
	{
		name: "members", group: "Groups",
		usage:   "members list [--json] | members track <group> | members untrack <group>",
		summary: "record joins, leaves, promotions and demotions of chosen groups",
		details: `For each tracked group, every membership change WhatsApp reports — join,
leave, promote, demote — becomes one event per member affected. Each is
stored in archive.db (kept members-ttl, default 90d, see 'config') and
published to fairway's events API as topic whatsapp.group.members, scope
whatsapp.members:<group jid> (see 'help receiving'). Nothing is recorded for
untracked groups. Tracking applies live; untrack deletes the group's stored
events at once (subscribers keep what they received).

Event (schema v1):
  {"schema_version":1, "id":"evt_wa_gm_…", "ts":"2026-10-21T13:02:00Z",
   "chat_jid":"120363…@g.us", "chat_name":"…",
   "action":"join|leave|promote|demote",
   "member":"<hash>", "actor":"<hash>"|null,
   "via":"invite_link|added|removed|left"|null}

member and actor are never numbers or JIDs: they are HMAC-SHA256 of the
user's WhatsApp id (the LID when known) under a secret of this installation
(members.key), truncated to 32 hex characters. The same person gets the same
hash in every group and every event on this installation, so "did whoever
left join before?" has an answer; a different installation, or a lost
members.key, gives unrelated hashes. actor is who made the change (null
when WhatsApp does not say); via is how: invite_link (joined by link),
added (by an admin), removed (by an admin), left (on their own), or null.
ids are stable: a change WhatsApp redelivers keeps its id. Changes made
while the daemon was offline arrive when it reconnects, as WhatsApp holds
them, with their original ts.

Catch up with POST <prefix>/groups/events (see 'help api').`,
		examples: []string{`members track "Fisgou Descontos #12"`, "members list", "members list --json", "members untrack <group>"},
	},
	{
		name: "send", group: "Sending",
		usage:   "send <chat> (--text T | --stdin | --file F [--text caption]) [--link-url U [--link-title T] [--link-description D] [--link-image F]] [--idempotency-key K] [--dry-run] [--json]",
		summary: "send a text message or a file through the daemon's policy",
		details: `Asks the running daemon to send a text message or, with --file, an image,
video, audio or document (--text becomes its caption; see 'help media').
Every check of 'help sending' applies, files included; refusals exit with
code 3 and print the refusal code. --dry-run runs all checks without
sending. --idempotency-key makes retries safe: a repeated key returns the
first result (duplicate=true) instead of sending again — always pass one
from automation. Shows "typing…" first when humanize is on.

--link-url shows a preview card for a link of the text, with
--link-title, --link-description and --link-image (JPEG/PNG). The daemon
never fetches the link: the card shows what you pass. Not with --file.

The daemon must be running; with it stopped, send fails (exit 1).`,
		examples: []string{
			`send "Vini Eduqo" --text "Fala Vini!" --dry-run`,
			`send "Vini Eduqo" --text "Fala Vini!" --idempotency-key alert-2026-10-17-1`,
			`echo "texto longo" | {prog} send 5512982016477 --stdin --json`,
			`send "Promos da Casa" --file ./oferta.jpg --text "Ração 30% off" --idempotency-key promo-881`,
			`send "Vini Eduqo" --file ./audio.ogg --voice-note`,
			`send "Promos da Casa" --text "Ração 30% off https://amzn.to/x" --link-url https://amzn.to/x --link-title "Ração 15kg" --link-image ./racao.jpg`,
		},
	},
	{
		name: "allow", group: "Sending",
		usage:   "allow <chat>",
		summary: "add a chat to the send allowlist",
		details: `Lets Shipyard send to this chat. Groups additionally need
'config set allow-groups true' first — use it for groups you run (e.g. your
own promotions group); posting into other people's groups is the pattern
WhatsApp bans most. Allowing is not enough on its own: the chat also needs a
prior conversation, and sends count against the limits (see 'help sending',
'limits').`,
		examples: []string{`allow "Vini Eduqo"`, `config set allow-groups true && allow "Minhas Promos"`},
	},
	{
		name: "deny", group: "Sending",
		usage:    "deny <chat>",
		summary:  "remove a chat from the send allowlist",
		details:  `Removes the chat from the allowlist; later sends are refused with not_allowed.`,
		examples: []string{`deny "Vini Eduqo"`},
	},
	{
		name: "limits", group: "Sending",
		usage:   "limits [chat] [--json] | limits set <per-chat|per-group|global|joins> <count>/<window> | limits set join-interval <duration> | limits reset",
		summary: "show send limits with live usage; change or reset them",
		details: `Shows, in plain words, how many messages may be sent per contact, per group
and overall, how many were sent in the current window, how many are left and
when the next slot opens. With a chat, also answers "can I send there right
now?" and lists what blocks it (paused, groups_disabled, not_allowed,
no_history, rate_limited) with the fix for each.

Limits are sliding windows over the send log (they survive restarts):

  per-chat   each contact          default 6 per 10 minutes
  per-group  each group            default 20 per hour
  global     all chats together    default 60 per hour
  joins      group join requests   default 3 per day, at least 10m apart
             (join-interval); see 'help group'

'limits set' takes <count>/<window>; windows accept 10m, 1h, 1d or a bare
unit (20/h, 60/hour, 100/day), between 1 minute and 1 day. Changes apply to
the next send without a restart. 'limits reset' restores the defaults.
Agents can read the same data with the wa_limits tool.`,
		examples: []string{"limits", `limits "Vini Eduqo"`, "limits set per-group 30/h", "limits set joins 5/1d", "limits set join-interval 30m", "limits reset", "limits --json"},
	},
	{
		name: "pause", group: "Sending",
		usage:   "pause",
		summary: "emergency stop: refuse every send, join and leave until resume",
		details: `Sets paused=true in config.json. Takes effect on the next send, join or
leave, without a restart. Archiving continues.`,
		examples: []string{"pause"},
	},
	{
		name: "resume", group: "Sending",
		usage:    "resume",
		summary:  "lift a pause",
		details:  `Sets paused=false in config.json.`,
		examples: []string{"resume"},
	},
	{
		name: "tools", group: "Agents",
		usage:   "tools install [--dir D] [--force]",
		summary: "write wa_send / wa_chats / wa_history definitions for crew",
		details: `Writes wa_send.yaml, wa_chats.yaml and wa_history.yaml into the crew tool
library ($SHIPYARD_HOME/crew/tools by default). Each runs '<this binary> tool
<name>'. Refuses to overwrite without --force. See 'help agent-tools'.`,
		examples: []string{"tools install", "tools install --force"},
	},
	{
		name: "tool", group: "Agents",
		usage:   "tool <send|chats|history|limits>",
		summary: "run one crew exec tool (JSON on stdin, envelope on stdout)",
		details: `Implements the crew exec tool contract directly: reads one JSON object from
stdin and prints {"ok":true,"data":…} or {"ok":false,"error":…,"details":…}.
Always exits 0 so the envelope reaches the agent. See 'help agent-tools' for inputs
and outputs.`,
		examples: []string{`echo '{"search":"vini"}' | tool chats`},
	},
}

type topicDoc struct{ name, summary, body string }

var topics = []topicDoc{
	{"multi-account", "several numbers in one installation: isolation, scopes, events", `An account is one paired number. Each keeps to itself: its session and lock,
archive and media, watched chats and TTLs, allowlist, allow-groups,
allow-joins, pause, send limits and their usage, routes and publish list,
connection state and failures (accounts/<id>/, or the addon root for the
number paired before accounts existed). The installation shares: the daemon,
the control socket, the query API and its token, fairway delivery, and
members.key, so one member hashes the same on every account.

Picking an account
  CLI       --account <id> before or after the command; none = the default.
  socket    "account" in every method's params; results carry it back.
            accounts lists them, reload re-reads accounts.json.
  API       "account" in the body; none = the default. Responses and list
            items carry it. chats, messages and groups/events also take
            "account": "*" for every account the client may see (cursors of
            such a query only work with "*").
  comms     'shipyard comms channel add --type whatsapp --account <id>'.

Scopes name the account in the resource: whatsapp.read:<account>/<chat>,
with globs per segment (whatsapp.send:n2/*, whatsapp.members:*/*). A scope
without an account (whatsapp.read:<chat>, whatsapp.read:*, whatsapp.read)
covers the default account only, so a client granted before accounts existed
reaches no other number. whatsapp.accounts lets a client list the accounts
with full phone numbers (POST /v1/accounts).

Events carry the account: data.metadata.account on whatsapp.message,
data.account on whatsapp.group.members and whatsapp.group.self, and the
scope in the account-qualified form (the default account's events also keep
the flat one). A group two accounts are in is seen twice: one
whatsapp.message per account (event ids differ; deduplicate by chat_jid plus
message id if you want one), and one whatsapp.group.members per account with
the same event id (deduplicating by id keeps one).`},
	{"sending", "the send policy, refusal codes and how to send safely", `Only the running daemon sends. send, the wa_send tool and 'shipyard comms send
--channel <whatsapp>' are thin clients of its control socket (run/wa.sock);
one place applies every check, whoever asks — a person, a crew tool, or an
agent with a shell. The chat may be a JID, a name or a phone number; the
daemon resolves it against the catalog. Checks, in order (the first failure
wins):

  1. idempotency key already used → return that send, send nothing    —
  2. empty text, invalid UTF-8, ambiguous name, not a user/group JID   invalid
  3. longer than max_chars                                             too_long
  4. chat not in the catalog                                           unknown_chat
  5. sending paused                                                    paused
  6. chat is a group and allow-groups is off                           groups_disabled
     chat not on the allowlist                                         not_allowed
  7. no conversation ever seen in the chat                             no_history
  8. over the chat's limit (per-chat / per-group) or the global one    rate_limited
  9. daemon not connected to WhatsApp                                  not_connected
  10. WhatsApp rejected the message                                    send_failed

"Conversation seen" (no_history) means at least one message in either
direction was observed in that chat — watched or not — since the daemon began
tracking, or reported by the initial history sync. To unblock a new chat, a
person sends or receives one message there from the phone. This is deliberate:
a fresh number opening conversations automatically looks like spam.

Rate limits count the persistent send log, so restarts do not reset them.
'limits' (or the wa_limits tool) shows them with live usage. rate_limited
refusals carry retry_after_seconds (error.data, details, or the CLI message).
A refusal is final for that request: do not retry not_allowed,
groups_disabled, no_history or paused; retry rate_limited only after
retry_after_seconds. Never work around a
refusal (another chat, another number, splitting the text).

Safe sending from automation:
  - pass an idempotency key derived from the work item (e.g. alert id), so a
    retry after a timeout never sends twice;
  - dry-run first when the text was generated, and have a person approve;
  - one message, short, no links or media from a new number;
  - check 'status' for temporary_ban and stop everything if present.`},
	{"receiving", "how received messages reach agents (routes, payload, retries)", `The daemon receives every message of the account. For each new message it:
  1. archives it if the chat is watched (see 'help files');
  2. records the chat's last activity (unblocks sending, see 'help sending');
  3. if the chat has a route ('route set'), POSTs an event to fairway at
     http://<fairway_addr><path>, with header X-Trace-Id;
  4. if the chat is selected by 'publish', publishes it to fairway's events
     API (see "Events for external systems" below).

Event (comms Message envelope, schema v1):
  {"schema_version":1, "id":"<msg id>", "trace_id":"…", "channel":"whatsapp",
   "direction":"inbound",
   "from":{"channel":"whatsapp","raw":"5512…@s.whatsapp.net","display":"Vini Eduqo"},
   "to":[{"channel":"whatsapp","raw":"<own number>@s.whatsapp.net"}],
   "body":"<text or caption>",
   "metadata":{"chat_jid":"…","chat_name":"…","chat_kind":"dm|group|self",
               "from_me":"false","kind":"text|image|audio|…","reply_to":"…"},
   "ts":"2026-10-17T17:13:36Z"}

Media messages add media_* metadata (see 'help media'): media_status,
media_mime_type, media_size, media_seconds, media_voice_note, media_file_name,
media_sha256, media_reason and, on route deliveries only, media_path — the
local file, ready to read. A watched chat's media message is delivered after
its download ends (a few seconds), so it can arrive after later text.

To answer, an agent sends to metadata.chat_jid with wa_send (the chat must be
allowlisted). Use metadata.chat_jid as the crew conversation key for
stateful agents: key: "{{input.metadata.chat_jid}}".

Delivery runs on a background queue (256 events) so receiving never waits.
Network errors, 5xx and 429 are retried 3 times (2s, 4s, 8s); a 4xx is a
configuration error and is not retried. Undeliverable events are logged
(wa_delivery_failed) and dropped; watched chats keep them in the archive.
Edits and deletions are not delivered. fairway_addr defaults to the bind/port
in fairway's routes.json (127.0.0.1:9876); override with
'config set fairway-addr host:port'.

Events for external systems:
Every new message of a chat selected by 'publish' (own messages only with
include-own) is POSTed to http://<fairway_addr>/_shipyard/v1/events as
  {"id":"evt_wa_<account>_<msg id>", "topic":"whatsapp.message",
   "scope":"whatsapp.read:<chat_jid>", "source":"comms-whatsapp",
   "occurred_at":"…", "data":<the envelope above>}
Fairway forwards it, signed, to each subscription for the topic whose client
also holds the scope, so a system subscribed with 'whatsapp.read:<group jid>'
gets that group only and 'whatsapp.read:*' gets everything. Grant and
subscribe on the fairway side:
  shipyard fairway client scopes <client> \
      --scope events.subscribe:whatsapp.message --scope 'whatsapp.read:<chat_jid>'
  shipyard fairway subscription add <client> --topic whatsapp.message \
      --url https://…
The event id is stable per message, so subscribers can deduplicate retries.
Publishing uses the same queue and retries as routes.

Membership changes of groups tracked with 'members track' are published the
same way as topic whatsapp.group.members, scope whatsapp.members:<group jid>
(payload in 'help members'):
  shipyard fairway client scopes <client> \
      --scope events.subscribe:whatsapp.group.members \
      --scope 'whatsapp.members:<group jid>'
  shipyard fairway subscription add <client> --topic whatsapp.group.members \
      --url https://…

Changes of the account's own participation (joined, left, removed,
request_sent; payload in 'help group') are published as topic
whatsapp.group.self, scope whatsapp.join:<group jid>:
  shipyard fairway client scopes <client> \
      --scope events.subscribe:whatsapp.group.self --scope whatsapp.join
  shipyard fairway subscription add <client> --topic whatsapp.group.self \
      --url https://…`},
	{"agent-tools", "crew tool contract for wa_send, wa_chats and wa_history", `'tools install' writes crew tool definitions that run '<binary> tool <name>'.
Input: one JSON object on stdin. Output: an envelope on stdout, exit 0.

wa_send     in:  chat (name, phone or JID), text, file? (absolute path; text is
                 the caption), voice_note?, idempotency_key?, dry_run?
            out: msg_id, kind, chat, chat_name, sent_at, duplicate, dry_run
            refusal: {"ok":false,"error":"…","details":{"code":"no_history"}}
wa_chats    in:  search?, watched?
            out: chats[{jid,name,kind,watched,send_allowed}] (≤50), total, truncated
wa_limits   in:  chat?
            out: per_chat, per_group, global {limit, human, used, remaining,
                 next_free_at, retry_after_seconds}, allow_groups, paused,
                 chat {can_send_now, blockers[], usage, retry_after_seconds}
wa_history  in:  chat, since? (default 24h), limit? (default 200, max 500)
            out: chat{jid,name}, messages[{id,sender_jid,sender_name,from_me,
                 ts,kind,text,reply_to,via_shipyard,media?}]  (watched chats only;
                 media.path is the downloaded file, see 'help media')

Agents that send should also set 'builtin_tools: []' in agent.yaml (crew ≥
0.7.0) so the policy-checked tool is their only way out. The daemon enforces
the policy either way.`},
	{"files", "what is stored where, and what is never stored", `All state lives in $SHIPYARD_HOME/comms/whatsapp (default ~/.shipyard/comms/
whatsapp), mode 0700. The first account's files are at the root; each other
account has the same set under accounts/<id>/ (see 'help multi-account').
accounts.json, members.key, api.token, api-routes/, uploads/, run/wa.sock and
run/daemon.lock are the installation's, at the root only:

  accounts.json     the accounts (id, label, directory) and the default
  config.json       settings (see 'help config')
  session.db        the linked device's keys — whoever has this file can act
                    as the device; protect it like a password
  archive.db        SQLite: chat catalog (name, kind, watched, TTL, allowlist,
                    last activity), messages of watched chats only, the
                    send log (30 days) and member events of tracked groups
                    (members-ttl, hashes only)
  members.key       secret behind member hashes (0600); keep it with backups,
                    a new one makes new hashes unlinkable to old ones
  run/status.json   daemon heartbeat and connection state
  run/wa.sock       control socket (0600)
  run/wa.lock       one process owns the session at a time

Message content is stored only for watched chats and is deleted after its TTL
(max 90d); unwatch deletes it at once. Message bodies never go to the logs
(~/.shipyard/logs/comms/), only chat ids and counts. Attachments of watched
chats are files under media/ (see 'help media') and expire with their
message.`},
	{"media", "images, audio, video and files: receiving, retention, access, sending", `Receiving: for each image, audio (voice notes included), video, document or
sticker received in a WATCHED chat, the daemon downloads the file in the background
into media/ next to archive.db (mode 0700/0600), named by a hash of chat and
message id, with an extension from the MIME type (.jpg, .ogg, .mp4, .pdf…).
Unwatched chats never get files, even when routed.

What is downloaded is 'config set media-download' (default
image,audio,video,file; "off" disables) up to 'config set media-max-size'
(default 25MB, max 100MB). Changes apply live.

Every media message records a status (history --json → "media", envelopes →
metadata.media_status):
  stored   the file is on disk (path / media_path, or POST <prefix>/media)
  pending  download queued; a route delivery waits for it
  skipped  not downloaded by policy; media_reason says which
  failed   download failed or was interrupted by a restart; not retried

Files are deleted with their message: TTL prune, unwatch, and "delete for
everyone" all remove them, and the hourly prune also removes any file no
message points to. Voice notes are Opus in Ogg (audio/ogg; codecs=opus):
transcribe them before handing them to a model that cannot hear.

Reading the files:
  local agents   metadata.media_path of the routed event, or history --json
  other systems  POST <prefix>/media through fairway ('help api'), with the
                 envelope's id and chat

Sending (send --file, wa_send's file, POST <prefix>/send with media) goes
through the same policy as text and counts as one message for the limits.
The type comes from mime_type, else the file name, else the bytes:
  image  JPEG or PNG (checked against the bytes), with a small preview
  video  MP4
  audio  any audio/*; Ogg/Opus can go as a voice note (voice_note); audio
         takes no caption
  file   anything else, as a document named file_name (default: its name)
Up to 'config set media-send-max-size' (default 16MB). The upload to
WhatsApp is reused for 30 minutes, so the same file sent to several chats
(a broadcast) uploads once. In watched chats a copy is kept like a received
attachment (history shows it) and expires with the message. 'sent' lists
each send with its kind.`},
	{"exit-codes", "exit codes of every command", `  0   success
  1   usage or runtime error (daemon not running, chat not found, …)
  3   refused by the policy (send, group join/leave/preview; the code is in
      the message)
  10  serve: another process owns the session (daemon already running)
  20  serve: not paired
  30  serve: runtime error, or the session was taken over by another client
  40  serve: logged out by the phone — pair again`},
}

func findCmd(name string) (cmdDoc, bool) {
	i := slices.IndexFunc(cmdDocs, func(c cmdDoc) bool { return c.name == name })
	if i < 0 {
		return cmdDoc{}, false
	}
	return cmdDocs[i], true
}

// printOverview is `help` with no arguments: enough context for a reader
// (human or agent) that knows nothing about this tool.
func printOverview(w io.Writer) {
	prog := progName()
	fmt.Fprintf(w, `%s

Links a WhatsApp account to this machine as a companion device (like WhatsApp
Web), keeps a local, TTL-bound archive of the chats you choose to watch, and
sends text messages only through a daemon that enforces an allowlist, a
prior-conversation rule and rate limits. Part of the Shipyard comms family.

Usage: %s [--account <id>] <command> [flags]
       %s help <command|topic>     (or <command> --help)

Concepts
  account     one paired number; --account <id> picks it (default: the default)
  catalog     every known chat: contacts, groups, the self chat
  watch       archive a chat's messages from now on; TTL deletes them later
  daemon      'serve' holds the connection; required for sending
  allowlist   chats Shipyard may message ('allow'); groups also need allow-groups
  limits      per contact / per group / overall send caps ('limits')
  no_history  a chat needs a prior human conversation before the first send

`, app.Info(), prog, prog)
	for _, g := range groups {
		fmt.Fprintln(w, g)
		for _, c := range cmdDocs {
			if c.group == g {
				fmt.Fprintf(w, "  %-9s %s\n", c.name, c.summary)
			}
		}
		fmt.Fprintln(w)
	}
	fmt.Fprintln(w, "Topics")
	for _, t := range topics {
		fmt.Fprintf(w, "  %-11s %s\n", t.name, t.summary)
	}
	fmt.Fprintf(w, `
Rules for agents
  - Read 'help sending' before sending anything; never work around a refusal.
  - Always pass an idempotency key when sending from automation.
  - If 'status' shows temporary_ban, stop all automation and tell a person.
  - session.db is a credential; never copy or print it.

Version %s · state in %s
`, app.Version, stateDir())
}

func stateDir() string {
	if h, err := wa.Home(); err == nil {
		return h
	}
	return "~/.shipyard/comms/whatsapp"
}

// printCmdHelp prints one command's help. fs, when non-nil, supplies the
// authoritative flag list.
func printCmdHelp(w io.Writer, c cmdDoc, fs *flag.FlagSet) {
	prog := progName()
	fmt.Fprintf(w, "%s %s — %s\n\nUsage: %s %s\n\n%s\n", prog, c.name, c.summary, prog, c.usage, c.details)
	if fs != nil {
		var flags strings.Builder
		fs.SetOutput(&flags)
		fs.PrintDefaults()
		if flags.Len() > 0 {
			fmt.Fprintf(w, "\nFlags:\n%s", flags.String())
		}
	}
	if len(c.examples) > 0 {
		fmt.Fprintln(w, "\nExamples:")
		// Examples are prefixed with the program name unless they place it
		// themselves ({prog}, e.g. after a pipe) or run another command.
		for _, ex := range c.examples {
			switch {
			case strings.Contains(ex, "{prog}"):
				ex = strings.ReplaceAll(ex, "{prog}", prog)
			case !strings.HasPrefix(ex, "shipyard "):
				ex = prog + " " + ex
			}
			fmt.Fprintf(w, "  %s\n", ex)
		}
	}
}

// runHelp is `help [command|topic]`. Command help is produced by running
// the command itself with --help, so the flags shown are the real ones.
func runHelp(ctx context.Context, e env, args []string) error {
	switch {
	case len(args) == 0:
		printOverview(e.stdout)
		return nil
	case len(args) > 1:
		return errors.New("usage: help [command|topic]")
	}
	if _, ok := findCmd(args[0]); ok {
		return dispatch(ctx, e, []string{args[0], "--help"})
	}
	if i := slices.IndexFunc(topics, func(t topicDoc) bool { return t.name == args[0] }); i >= 0 {
		fmt.Fprintf(e.stdout, "%s — %s\n\n%s\n", topics[i].name, topics[i].summary, topics[i].body)
		return nil
	}
	return fmt.Errorf("no help for %q; run '%s help' for the list", args[0], progName())
}

// errHelpShown signals that a command printed its help; run() maps it to
// exit 0.
var errHelpShown = errors.New("help shown")

// cmdFlags is a command's FlagSet plus what it needs to print that
// command's help on -h/--help.
type cmdFlags struct {
	*flag.FlagSet
	doc cmdDoc
	out io.Writer
}

func newFlags(name string, e env) *cmdFlags {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	fs.Usage = func() {} // help is printed by parse, errors get a hint instead
	doc, _ := findCmd(strings.Fields(name)[0])
	return &cmdFlags{FlagSet: fs, doc: doc, out: e.stdout}
}

// parse runs the FlagSet over args while allowing flags after positionals
// (`watch Família --ttl 7d`), which the flag package alone stops at.
// -h/--help prints the command's help and returns errHelpShown.
func parse(fs *cmdFlags, args []string) ([]string, error) {
	var positional []string
	for {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				printCmdHelp(fs.out, fs.doc, fs.FlagSet)
				return nil, errHelpShown
			}
			return nil, fmt.Errorf("%w (see '%s %s --help')", err, progName(), fs.doc.name)
		}
		args = fs.Args()
		if len(args) == 0 {
			return positional, nil
		}
		positional = append(positional, args[0])
		args = args[1:]
	}
}
