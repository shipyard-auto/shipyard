# Integrating a system with WhatsApp through Shipyard

This guide is for whoever builds a **client**: a separate system, such as a
promotions manager, that receives the messages Shipyard's WhatsApp daemon
captures, fetches their images, and optionally sends messages back. It
covers both sides:

- the operator, who sets up the machine;
- the client developer, who writes code against the contract.

## 1. How it fits together

```
 WhatsApp ─(persistent WebSocket)─▶ shipyard-comms-whatsapp daemon
                                      │  archives watched chats, downloads media
                                      │
              (1) each new message of ▼ the chats selected by 'publish'
                     POST 127.0.0.1:9876/_shipyard/v1/events   (loopback only)
                                      │
                                   fairway ── the only network-facing component
                                      │
              (2) webhook, signed with the client's own secret
                                      ▼
                              your client  ──(3) signed requests──▶ fairway
                                                 /api/whatsapp/media     fetch an image
                                                 /api/whatsapp/messages  catch up after downtime
                                                 /api/whatsapp/send      send (optional)
```

- **Push, not polling.** The daemon holds a WebSocket to WhatsApp and
  publishes each new message as an event. Fairway delivers it to your
  webhook within seconds. Your client never asks "anything new?".
- **Only selected chats are published.** The operator chooses them with
  `publish` (usually `watched`). Nothing else reaches fairway, so a chat the
  client posts into, such as its own broadcast group, can stay out of the
  event stream entirely.
- **One protocol for both directions.** Fairway signs what it sends you,
  and you sign what you send to fairway, with the same secret and the same
  scheme (§3).
- **Fairway stays domain-agnostic.** It knows clients, scopes and topics,
  not chats. The WhatsApp daemon decides which chats a client may see.
- **The pull API is for recovery only.** Webhooks are retried for about
  8 minutes, from fairway's in-memory queue. A client that was down longer
  reads what it missed through the cursor-paginated `/messages` endpoint,
  once, at startup.

## 2. Operator setup (once per machine)

Shipyard 1.3.32+ and comms-whatsapp 0.9+, with the daemon paired and
running, and the chats of interest watched (`shipyard comms whatsapp watch
<chat>`). Only watched chats have messages and media.

```bash
# Choose what is published to fairway's event bus. "watched" follows
# 'watch'; a chat name/JID or '*' (everything) also work.
shipyard comms whatsapp publish add watched

# The daemon's API (loopback), plus ready fairway route definitions
shipyard comms whatsapp api enable
shipyard service restart <whatsapp service id>      # the API starts with the daemon

# Register the routes the client uses (signed; fairway checks the scope name)
for r in messages chats media; do
  shipyard fairway route add --from-file ~/.shipyard/comms/whatsapp/api-routes/$r.json
done
# Only if the client sends:
for r in send upload limits; do
  shipyard fairway route add --from-file ~/.shipyard/comms/whatsapp/api-routes/$r.json
done

# Create the client. The secret is printed ONCE; hand it over securely.
shipyard fairway client add promo-manager \
  --scope events.subscribe:whatsapp.message \
  --scope 'whatsapp.read:120363408656714802@g.us' \
  --scope 'whatsapp.read:554197440172-1534527143@g.us'
#  add --scope 'whatsapp.send:<group jid>' per chat it may post to
```

**Scopes.** Each scope is `name:resource`, and `*` works as a glob. A scope
without a resource covers every chat. On an installation with several
numbers (accounts, §10) the resource names the account,
`whatsapp.read:<account>/<chat jid>`; the forms below, without an account,
cover the default account only.

| Scope | Grants |
|---|---|
| `events.subscribe:whatsapp.message` | registering a webhook for new messages |
| `whatsapp.read:<chat jid>` | receiving that chat's events; reading its messages and media |
| `whatsapp.send:<chat jid>` | sending to that chat (`/send`), uploading (`/upload`), `/limits` |
| `events.subscribe:whatsapp.group.members` | registering a webhook for membership changes (§6) |
| `whatsapp.members:<group jid>` | that group's counts (`/groups/info`) and membership events (`/groups/events`, webhooks); **no** message access (§6) |
| `whatsapp.join` (no resource) | inspecting invites and joining groups by link (`/groups/invite`, `/groups/join`); **no** message access (§7) |
| `whatsapp.join:<group jid>` | leaving that group (`/groups/leave`) and receiving its `whatsapp.group.self` events (§7) |
| `events.subscribe:whatsapp.group.self` | registering a webhook for the number's own joins and leaves (§7) |

Find JIDs with `shipyard comms whatsapp chats --watched`. Use
`fairway client scopes <id> --scope …` to replace a client's scopes,
`client rotate` to issue a new secret, and `client disable` to block it.

**Sending needs the owner's consent as well as the scope.** The chat must be
on the allowlist (`shipyard comms whatsapp allow <chat>`). Groups also need
`config set allow-groups true`. Rate limits apply: `limits`, `limits set
per-group 30/h`. Every send is audited with the client id:
`shipyard comms whatsapp sent --client promo-manager`.

## 3. Signing (Shipyard v1)

Every request to fairway, and every webhook fairway sends you, carries:

```
X-Shipyard-Client:    <client id>
X-Shipyard-Timestamp: <unix seconds>
X-Shipyard-Nonce:     <random, never reused, e.g. 32 hex chars>
X-Shipyard-Signature: v1=<hex(HMAC-SHA256(secret, string_to_sign))>
```

`string_to_sign` is these seven lines joined by `\n`:

```
v1
<METHOD, upper case>
<path, URL-decoded, "/" if empty>     e.g. /api/whatsapp/messages
<raw query string, "" if none>
<the timestamp header>
<the nonce header>
<hex(SHA-256(exact body bytes))>       body "" → e3b0c442…b855
```

- The HMAC key is the **whole secret string** as bytes, `shps_` prefix
  included.
- Hash the body bytes you actually send. Don't re-serialize the JSON.
- The verifier rejects a timestamp more than **5 minutes** from its clock,
  a reused nonce, an unknown or disabled client, and a signature mismatch.
  All of these return `401` with the same message. Keep the clock in sync
  (NTP).
- Test vector (it must match before anything else will work):
  - secret `shps_secret`, `POST /api/wa/history?chat=x`
  - ts `1792267200`, nonce `abc123`, body `{"since":"1h"}`
  - expected signature `v1=2d813834e16ac500f0a133ec5270e201d086e40b0f96d7cf8e48db64f9a9b360`
  - Make it a unit test in your client. The CLI can also produce a valid
    request to compare against: `shipyard fairway client sign --client <id>
    --secret-file <f> --url <url> --body '<json>' --curl`.

```python
def sign(secret, method, path, query, ts, nonce, body: bytes) -> str:
    sts = "\n".join(["v1", method.upper(), path or "/", query, str(ts), nonce,
                     hashlib.sha256(body).hexdigest()])
    return "v1=" + hmac.new(secret.encode(), sts.encode(), hashlib.sha256).hexdigest()
```

```js
const sts = ["v1", method.toUpperCase(), path || "/", query, String(ts), nonce,
             crypto.createHash("sha256").update(body).digest("hex")].join("\n");
const sig = "v1=" + crypto.createHmac("sha256", secret).update(sts).digest("hex");
```

## 4. Receiving messages

### 4.1 Register the webhook (at every startup, idempotently)

Your client exposes an HTTP endpoint and tells fairway about it. The
endpoint is normally on loopback when it runs on the same machine, since
plain `http` is only accepted for loopback; anything else needs `https`.

```
GET  /_shipyard/v1/subscriptions                 → [{id, clientId, topic, url, createdAt, stats}]
POST /_shipyard/v1/subscriptions  {"topic":"whatsapp.message","url":"http://127.0.0.1:9100/hooks/whatsapp"}
                                                 → 201 {id, …}
DELETE /_shipyard/v1/subscriptions/{id}          → 204
```

All three requests are signed. Registering the same URL twice creates two
subscriptions, which means two deliveries per message. So **list first and
create only if missing**. The operator can also manage subscriptions with
`shipyard fairway subscription add|list|test|rm`. `test` sends a
`shipyard.ping` event.

### 4.2 The webhook

`POST <your url>`, signed with **your** secret. Besides the four signature
headers it carries `X-Shipyard-Event-Id`, `X-Shipyard-Event-Topic` and
`X-Shipyard-Delivery-Attempt`. Body:

```json
{
  "id": "evt_wa_default_3EB05D6D9931CFE721994A",
  "topic": "whatsapp.message",
  "scope": "whatsapp.read:120363408656714802@g.us",
  "source": "comms-whatsapp",
  "occurred_at": "2026-10-19T17:21:20Z",
  "data": {
    "schema_version": 1,
    "id": "3EB05D6D9931CFE721994A",
    "channel": "whatsapp",
    "direction": "inbound",
    "from": {"channel": "whatsapp", "raw": "5511…@s.whatsapp.net", "display": "Herói"},
    "to": [{"channel": "whatsapp", "raw": "<own number>@s.whatsapp.net"}],
    "body": "*A TESTOSTERONA QUE TE FALTA* …",
    "metadata": {
      "chat_jid": "120363408656714802@g.us",
      "chat_name": "Herói da Promo #1213",
      "chat_kind": "group",
      "from_me": "false",
      "kind": "image",
      "reply_to": "",
      "media_status": "stored",
      "media_mime_type": "image/jpeg",
      "media_size": "224670",
      "media_sha256": "…"
    },
    "ts": "2026-10-19T17:21:20Z"
  }
}
```

- `data` is the comms Message envelope, the same shape `/messages` returns.
- `metadata.kind` is one of text, image, audio, video, file, sticker,
  location, contact, poll or other. `body` holds the text or caption.
- Media messages add these `media_*` fields: `media_status`,
  `media_mime_type`, `media_size`, `media_seconds`, `media_voice_note`,
  `media_file_name`, `media_sha256` and `media_reason`.
- Fields with empty values are omitted.

**A correct receiver:**
1. Recomputes the signature with **your webhook's path** and the raw body,
   and checks the client id, the ±5 min window and that the nonce is unused.
   On any failure, answer `401`.
2. **Answers 2xx quickly**, then processes asynchronously. Fairway waits
   10 s. A timeout, a network error, `408`, `429` or `5xx` is retried after
   2 s, 10 s, 30 s, 2 min and 5 min, and then dropped. Other `4xx` answers
   are not retried.
3. **Dedupes by `data.id`.** Delivery is at-least-once, and the catch-up
   (§4.4) overlaps with webhooks by design.
4. Ignores topics it does not handle, such as `shipyard.ping`, but still
   answers 2xx.

A media message is published only after its download ends, so it can
arrive a few seconds after later text messages. Order by `data.ts` if
order matters.

### 4.3 Fetching an attachment

When `metadata.media_status` is `stored`:

```
POST /api/whatsapp/media  {"chat": "<metadata.chat_jid>", "id": "<data.id>", "offset": 0}
→ {"chat","id","mime_type","file_name","size","sha256","offset","length","eof","data":"<base64>"}
```

- Each response carries up to 2 MiB.
- Repeat with `offset = offset + length` until `eof` is true, then check
  `sha256` over the whole file.
- Other statuses:
  - `skipped`: the owner's download policy. `media_reason` says why, and
    `/media` answers `404 media_skipped`.
  - `failed`: `404 media_failed`.
  - `409 media_pending` is rare, because events wait for the download.
    Retry after a few seconds.
- Files expire with their message (the chat's TTL; `default-ttl` is 14
  days), so fetch what you need when the event arrives.

### 4.4 Catching up after downtime (once, at startup)

```
POST /api/whatsapp/messages  {"after": "<stored cursor>", "limit": 500}
     first run, no cursor:   {"since": "24h", "limit": 500}
→ {"messages": [<envelope>…], "next_cursor": "…", "has_more": true|false}
```

- Page until `has_more` is false. Store `next_cursor` whenever it is
  non-empty; it advances even when no message on the page is yours.
- Messages come in archive arrival order. A history sync can add old
  messages late.
- Optional filter: `"chat": "<jid|name>"`. Other optional fields: `since`
  as a duration (`7d`) or an RFC 3339 time, and `limit` from 1 to 500.
- **Register the webhook before catching up.** Then nothing falls between
  the two, and the overlap is removed by deduping.
- The cursor only moves when you call `/messages`. Don't call it in a loop:
  webhooks are the live path.

`POST /api/whatsapp/chats {"search"?, "kind"?, "watched_only"?}` lists the
chats you may read.

## 5. Sending (optional)

Requires `whatsapp.send:<chat>`, the chat on the owner's allowlist, and
`allow-groups` for groups (§2).

```
POST /api/whatsapp/send
{"chat": "<jid|name|phone>", "text": "Ração 30% off", "idempotency_key": "promo-881-grupoA",
 "dry_run": false, "media": {…}?, "link_preview": {…}?}
→ {"msg_id", "kind", "chat", "chat_name", "sent_at", "duplicate"}
```

- **Always pass `idempotency_key`.** Retrying with the same key returns the
  first result (`duplicate: true`) and never sends twice. Keys are per
  client.
- **Media.** `text` becomes the caption. Use
  `"media": {"data": "<base64>"}` up to 2 MiB, or
  `"media": {"upload_id": "up_…"}` for larger files. Optional fields:
  `mime_type`, `file_name` (for documents) and `voice_note` (Ogg/Opus).
  - Images are JPEG or PNG and get a preview.
  - Video is MP4.
  - Audio carries no caption.
  - Anything else goes as a document.
  - The limit is the owner's `media-send-max-size`, 16 MB by default.
- **Link preview.** A text message can carry the card WhatsApp shows
  above a link: `"link_preview": {"url": "https://amzn.to/…", "title"?,
  "description"?, "image"?: {"data"|"upload_id", "mime_type"?}}`.
  - `url` must appear in `text` exactly as written.
  - The daemon never fetches the URL. The card shows exactly what you pass,
    so short links and pages that block bots work too.
  - The image is JPEG or PNG. It goes as a large card, plus a small inline
    thumbnail for older clients. If the large upload fails, the message
    still goes out with the small one.
  - Not combined with `media`. The result `kind` is `text`.
- **Large files** are uploaded in chunks first, because fairway caps one
  request at 4 MB:

  ```
  POST /api/whatsapp/upload {"offset":0, "data":"<base64 ≤2 MiB>"}            → {"upload_id","size","sha256","expires_at"}
  POST /api/whatsapp/upload {"upload_id":"up_…", "offset":<size>, "data":"…"} → … until done
  ```

  `409 offset_mismatch` tells you the size to resume from. An upload is
  yours alone and can be sent to several chats. It expires an hour after
  its last chunk, and at most 10 can be open at once.
- **Broadcast.** Send once per group, each with its own idempotency key.
  The daemon reuses the uploaded file for 30 minutes, so the bytes go to
  WhatsApp only once.
- **Never read what you post.** If the client reposts what it receives
  (for example into its own broadcast group), give it only
  `whatsapp.send:<target>` and never `whatsapp.read:<target>`. Don't use
  read globs that could match the target either: JIDs share prefixes, so
  `whatsapp.read:120363*` matches many groups. Keep the target out of
  `publish` and keep `include-own` off. In the client, also drop events
  whose `metadata.chat_jid` is the target or whose `metadata.from_me` is
  `"true"`. Any one of these stops a feedback loop; together they survive a
  misconfiguration.
- **Check before a batch:**
  `POST /api/whatsapp/limits {"chat": "<jid>"}` returns `can_send_now`,
  `blockers` and `retry_after_seconds`, plus each limit's usage.

Refusals carry a code. Branch on the code, never on the message:

| HTTP | `error.code` | Meaning / what to do |
|---|---|---|
| 400 | `invalid`, `too_long` | fix the request; do not retry |
| 403 | `forbidden` | the client lacks the scope for this chat |
| 403 | `not_allowed`, `groups_disabled` | the owner has not allowed this chat or groups; do not retry |
| 404 | `unknown_upload` | the upload expired or belongs to another client |
| 409 | `no_history` | WhatsApp requires a prior conversation in that chat |
| 413 | `too_long` | the file is over the limit; upload, or shrink it |
| 429 | `rate_limited` | wait for `Retry-After` (also `retry_after_seconds`), then retry with the same key |
| 502 | `send_failed` | WhatsApp rejected the send; retry later with the same key |
| 503 | `paused`, `not_connected` | the owner paused sending, or the daemon is offline; retry later |

## 6. Group membership (optional)

For analytics of a group the client runs: member counts over time, joins
and leaves per day, retention. Available from comms-whatsapp 0.10.0.
Membership is a scope of its own, `whatsapp.members:<group jid>`. It gives
no access to the group's messages, and `whatsapp.read` gives no access to
membership. A client that posts offers into its own group can watch that
group's audience without reading it, so its posts never come back to it.

**Operator setup**

```bash
shipyard comms whatsapp members track "Fisgou Descontos #12"   # opt-in per group, applies live
shipyard comms whatsapp api enable          # rewrites the route files, adding groups-info/-events
shipyard fairway route add --from-file ~/.shipyard/comms/whatsapp/api-routes/groups-info.json
shipyard fairway route add --from-file ~/.shipyard/comms/whatsapp/api-routes/groups-events.json
shipyard fairway client scopes promo-manager \
  --scope events.subscribe:whatsapp.message --scope 'whatsapp.read:<source group jid>' … \
  --scope events.subscribe:whatsapp.group.members \
  --scope 'whatsapp.members:120363431473592108@g.us'
```

`client scopes` replaces the whole list, so repeat the scopes the client
already holds. `api enable` keeps the existing token and address. Only the
two new routes need `route add`.

### 6.1 Member counts

```
POST /api/whatsapp/groups/info   {"chat": "120363431473592108@g.us"}
→ 200 {"jid": "120363431473592108@g.us", "name": "Fisgou Descontos #12",
       "participants": 812, "admins": 3, "self_is_admin": true,
       "fetched_at": "2026-10-21T13:00:04Z", "cached": false}
```

These are counts only. The member list is never exposed. The daemon asks
WhatsApp at most once a minute per group and caches the answer for 10
minutes. A call within that window gets the cached answer, with
`"cached": true` and the original `fetched_at`. For a time series, one call
every 10 minutes or more is enough. Errors: `429 rate_limited` with
`Retry-After` (the last fetch failed less than a minute ago), `409
not_in_group`, `400 not_a_group`, `502 fetch_failed`.

### 6.2 Membership events (webhook)

Subscribe the same way as for messages (§4.1), with topic
`whatsapp.group.members`. There is one event per member affected, so a
batch add of 3 people produces 3 events:

```json
{"id": "evt_wa_gm_5f0c…", "topic": "whatsapp.group.members",
 "scope": "whatsapp.members:120363431473592108@g.us", "source": "comms-whatsapp",
 "occurred_at": "2026-10-21T13:02:00Z",
 "data": {
   "schema_version": 1,
   "id": "evt_wa_gm_5f0c…",
   "ts": "2026-10-21T13:02:00Z",
   "chat_jid": "120363431473592108@g.us",
   "chat_name": "Fisgou Descontos #12",
   "action": "join",
   "member": "9b1d3c0e7f2a4d6b8c1e0f3a5b7d9e2c",
   "actor": null,
   "via": "invite_link"}}
```

| Field | Meaning |
|---|---|
| `action` | `join`, `leave`, `promote`, `demote` |
| `member` | who was affected: a 32-hex hash, never a number or JID |
| `actor` | who made the change (hash), or `null` when WhatsApp does not say |
| `via` | `invite_link` (joined by link), `added` (by an admin), `removed` (by an admin), `left` (on their own), or `null` |

The hashes are HMAC-SHA256 of the user's WhatsApp id under a secret of this
installation, so they are pseudonymous data under LGPD, not anonymous. The
same person gets the same hash across events and groups on this
installation, so you can tell whether someone who left had joined before.
A different installation, or a lost `members.key`, produces unrelated
hashes. Treat hashes as opaque strings.

Ids are stable, because WhatsApp sometimes delivers a change twice: dedupe
on `id`. Changes that happen while the daemon is offline reach it when it
reconnects, since WhatsApp holds them. They keep their original `ts` and
are then published. Order by `ts` and do not rely on arrival order.

### 6.3 Catching up

This works like §4.4, with the same cursor rules:

```
POST /api/whatsapp/groups/events  {"chat": "<group jid>", "since": "7d", "limit": 100}
→ {"events": [<the "data" object above>…], "next_cursor": "…", "has_more": false}
then {"after": "<stored next_cursor>"} on each startup
```

Without `chat`, the response covers every group the client may see. Events
are kept for 90 days (`config set members-ttl`). Untracking a group deletes
its stored events.

## 7. Joining and leaving groups (optional)

For a client that adds source groups by invite link instead of someone
joining from the phone. Available from comms-whatsapp 0.11.0. Joining is
visible to the group's members and, done in bursts, is a pattern WhatsApp
penalizes, so it sits behind the same kind of policy as sending, enforced by
the daemon whoever asks:

| Rule | Default | Change with |
|---|---|---|
| Opt-in | off | `config set allow-joins true` |
| Join limit (requests that joined or wait for approval) | 3 per day | `limits set joins 5/1d` |
| Minimum interval between two join requests | 10 min | `limits set join-interval 30m` |
| Pause (`pause`) | — | blocks joins and leaves too |
| Not connected | — | refused at once, never queued |

`limits` (and `/limits`) shows the join limit with its usage, the interval
and when the next request is allowed. Leaving needs no opt-in and does not
count.

**Joining does not grant reading.** `whatsapp.join` lets the client get in,
not read: it still needs `whatsapp.read:<group jid>` from the operator, and
the group must be watched (`watch`) for messages to be archived and
published. Joining and watching stay separate steps, so a message that
arrives in the seconds between them is not archived.

**Operator setup**

```bash
shipyard comms whatsapp config set allow-joins true
shipyard comms whatsapp api enable          # rewrites the route files, adding groups-invite/-join/-leave
shipyard fairway route add --from-file ~/.shipyard/comms/whatsapp/api-routes/groups-invite.json
shipyard fairway route add --from-file ~/.shipyard/comms/whatsapp/api-routes/groups-join.json
shipyard fairway route add --from-file ~/.shipyard/comms/whatsapp/api-routes/groups-leave.json
shipyard fairway client scopes promo-manager … \
  --scope whatsapp.join --scope events.subscribe:whatsapp.group.self
```

On the same machine the CLI does the same, with the same policy:

```bash
shipyard comms whatsapp group preview https://chat.whatsapp.com/<code> --json
shipyard comms whatsapp group join https://chat.whatsapp.com/<code> --json
shipyard comms whatsapp group leave <group jid|name> --json
```

Exit code 0 is success, `pending` and `already_member` included; 3 is a
policy refusal (the code is in the message); anything else is a failure.

### 7.1 Inspecting an invite

```
POST /api/whatsapp/groups/invite  {"invite": "https://chat.whatsapp.com/<code>"}
→ 200 {"jid": "120363…@g.us", "name": "Ofertas do Zé", "participants": 812,
       "approval_required": false, "announce": false, "community": false,
       "already_member": false, "fetched_at": "2026-12-02T14:00:00Z", "cached": false}
```

`invite` is the link or the bare code. Nothing is joined. Counts only: the
member list is never exposed. Lookups are cached 10 minutes per invite and
WhatsApp is asked at most once a minute per invite (an invalid or revoked
answer is repeated within that minute without asking again). Neither the
opt-in nor pause applies, since this only reads. `community: true` is a
community (parent group), which cannot be joined; its groups can, by their
own links.

### 7.2 Joining

```
POST /api/whatsapp/groups/join  {"invite": "https://chat.whatsapp.com/<code>"}
→ 200 {"state": "joined", "jid": "120363…@g.us", "name": "Ofertas do Zé",
       "participants": 812, "approval_required": false}
```

| `state` | Meaning |
|---|---|
| `joined` | the number is a member now. The group is already in the catalog: `/chats`, `watch` and scopes on its JID work right away |
| `pending` | the group requires an admin's approval; the request was sent and waits. Approval arrives as a `whatsapp.group.self` event `joined` (§7.4) |
| `already_member` | the number already participates; nothing was sent and no limit was used |

A join is idempotent per group: repeating it answers `already_member`, or
`pending` while a request sent in the last 24 hours waits (it is not sent
again). `pending` counts against the limit, since the request went out;
`already_member` and refusals do not. A request WhatsApp rejected
(`join_failed`) does not count against the daily limit but does start the
minimum interval.

**WhatsApp does not report rejections.** A `pending` request that an admin
declines never turns into anything: give it a deadline on your side.

### 7.3 Leaving

```
POST /api/whatsapp/groups/leave  {"chat": "120363…@g.us"}
→ 200 {"state": "left", "jid": "120363…@g.us", "name": "Ofertas do Zé",
       "stopped_watch": true, "stopped_tracking": false}
```

`chat` is a JID or name, and the client needs `whatsapp.join:<that jid>` (or
the bare scope). `state` is `left`, or `already_left` when the number was not
a member (nothing was sent). Leaving stops watching and member tracking of
the group: nothing more can arrive. What was already archived is kept and
expires with its TTL. Joining again later does not resume them; `watch`
again.

### 7.4 Participation events (webhook)

Subscribe as in §4.1, with topic `whatsapp.group.self`. One event per change
of the number's own participation, however it happened (this API, the CLI,
the phone, an admin):

```json
{"id": "evt_wa_gs_3c9a…", "topic": "whatsapp.group.self",
 "scope": "whatsapp.join:120363…@g.us", "source": "comms-whatsapp",
 "occurred_at": "2026-12-02T14:00:00Z",
 "data": {
   "schema_version": 1,
   "id": "evt_wa_gs_3c9a…",
   "ts": "2026-12-02T14:00:00Z",
   "chat_jid": "120363…@g.us",
   "chat_name": "Ofertas do Zé",
   "action": "joined",
   "via": "invite_link"}}
```

| `action` | When |
|---|---|
| `joined` | the number became a member: a join, an approved request, an admin adding it, or a join from the phone |
| `request_sent` | a join ended `pending` |
| `left` | the number left (this API, the CLI or the phone) |
| `removed` | an admin removed the number |

`via` is `invite_link` (joined by link), `added` (by an admin) or `null`
(unknown, and always for `left` and `removed`). Dedupe on `id`. A change is
published once, even when both the join call and WhatsApp's own notification
report it. Changes made while the daemon was off are reconciled into the
catalog when it reconnects (`left_at` in `/chats`) but are not published.

### 7.5 Errors

| HTTP | `code` | Meaning |
|---|---|---|
| 403 | `forbidden` | the client lacks `whatsapp.join` (for invite/join: on every group) |
| 403 | `joins_disabled` | the operator has not run `config set allow-joins true` |
| 400 | `invite_invalid` | malformed link, or no such invite |
| 410 | `invite_revoked` | the link was revoked |
| 400 | `not_a_group` | the invite is a community's, or (leave) the chat is not a group |
| 429 | `rate_limited` | join limit or minimum interval; wait `Retry-After` |
| 503 | `paused`, `not_connected` | the number is paused, or the daemon is offline from WhatsApp |
| 502 | `join_failed`, `leave_failed` | WhatsApp refused (group full, banned…); the message carries its reason |
| 502 | `fetch_failed` | WhatsApp did not answer an invite lookup |

Over the local socket the same codes come in `error.data.code`, with
`retry_after_seconds` when it applies.

The invite is a credential: whoever has the link can join. The daemon never
stores it, and its logs carry only a 4-character prefix and a keyed hash.

## 8. Errors and troubleshooting

There are two error shapes.

- **Fairway** (authentication, route scope) answers `{"error": "<message>"}`:
  - `401` covers missing headers, a bad signature, clock skew, a replayed
    nonce and an unknown client.
  - `403 client lacks scope …` means the route's scope name is missing.
  - `404` means the route is not registered: the operator skipped a
    `route add`.
- **The WhatsApp API** answers `{"error": {"code", "message"}}`, as in the
  table above. It also uses `403 forbidden` for a chat that is not yours,
  and the same `403` for chats that don't exist.

| Symptom | Usual cause |
|---|---|
| Every request returns 401 | signature built over something else: re-encoded body, path with the host or query, missing `shps_` in the key, or the clock off by more than 5 min. Check your code against the test vector (§3). |
| Webhooks never arrive | no subscription (`GET /_shipyard/v1/subscriptions`), chat not selected by `publish list` (with `watched`: not watched), or no `whatsapp.read:<chat>` scope. `shipyard fairway subscription list` shows delivery stats and the last error. |
| Webhook arrives twice | two subscriptions for the same URL; list and delete one |
| Image event, but `/media` returns 404 | `media_status` is not `stored` (see `media_reason`), or the file expired with its message |
| `/send` returns 413 from fairway | body over 4 MB: use `/upload` |

## 9. Checklist for a production client

- [ ] Secret read from a file or secret store, never logged; supports rotation.
- [ ] Clock synced (NTP).
- [ ] Startup: register the webhook if missing, then catch up from the stored cursor.
- [ ] Webhook: verify the signature, timestamp window and nonce; answer 2xx fast; process asynchronously.
- [ ] Dedupe by message id; persist the cursor and recently seen ids.
- [ ] Fetch `stored` media promptly and check its sha256.
- [ ] Reposting: no read scope on the target chat, and own or target messages dropped in code (§5).
- [ ] Sending: an idempotency key per message and destination; honour `Retry-After`; check `/limits` before batches; never work around `not_allowed` or `groups_disabled`.
- [ ] Membership (if used): only `whatsapp.members` on the group you post to, never `whatsapp.read`; dedupe events by id; catch up from a stored `/groups/events` cursor.
- [ ] Monitor `shipyard fairway subscription list` (failures) and `shipyard comms whatsapp status`.

## 10. Several numbers (accounts)

One installation can run several paired numbers, called **accounts**, each
with a short id chosen by the operator (`principal`, `n2`). Each account has
its own session, archive, watched chats, allowlist, limits, pause and
failures; the installation shares fairway, the routes, the API token, your
client and its subscriptions, and the member-hash key. A client written for
one number keeps working unchanged: everything that names no account goes to
the **default** account.

Operator:

```bash
shipyard comms whatsapp accounts                       # id, label, phone, state (* = default)
shipyard comms whatsapp accounts rename default principal   # optional: name the first number
shipyard comms whatsapp accounts add n2 --label "Número 2"
shipyard comms whatsapp pair --account n2 --phone +5511988887777
shipyard comms whatsapp --account n2 watch "Grupo #13" --ttl 7d
shipyard comms whatsapp --account n2 config set allow-groups true
shipyard comms whatsapp --account n2 allow "Grupo #13"
shipyard fairway route add --from-file ~/.shipyard/comms/whatsapp/api-routes/accounts.json  # after 'api enable' again
```

Adding, pairing or removing an account never restarts the others, and one
account logged out or banned leaves the others connected.

**Scopes name the account.** `whatsapp.<name>:<account>/<chat jid>`, with a
glob per segment:

```bash
shipyard fairway client scopes promo-manager \
  --scope events.subscribe:whatsapp.message --scope events.subscribe:whatsapp.group.members \
  --scope 'whatsapp.send:principal/120363111111111111@g.us' \
  --scope 'whatsapp.send:n2/120363222222222222@g.us' \
  --scope 'whatsapp.members:principal/*' --scope 'whatsapp.members:n2/*' \
  --scope 'whatsapp.read:principal/120363333333333333@g.us' \
  --scope whatsapp.accounts
```

A scope without an account (`whatsapp.read:<chat>`, `whatsapp.read:*`, plain
`whatsapp.read`) covers the **default account only**, so no existing client
reaches a new number until the operator grants it. `whatsapp.read:*/*` is
every chat of every account. Fairway needs version 1.6+ for account scopes
on events (older versions deliver the default account's events to old-form
scopes only, and must not run with a second account).

**Requests.** Add `"account"` to the body of any endpoint; without it, the
default account answers. Responses carry `account` back.

```json
POST /api/whatsapp/send      {"account": "n2", "chat": "120363222222222222@g.us", "text": "…", "idempotency_key": "…"}
POST /api/whatsapp/groups/info  {"account": "n2", "chat": "120363222222222222@g.us"}
POST /api/whatsapp/groups/join  {"account": "n2", "invite": "https://chat.whatsapp.com/…"}
```

`/chats`, `/messages` and `/groups/events` also accept `"account": "*"`:
every account the client holds grants on, items tagged with their account.
A group two numbers are in appears once per account. A `*` page lists one
account's items after another's, and its `next_cursor` holds a position per
account: pass it back only to `*` queries (a single-account cursor is
refused there, and vice versa). With `*`, `chat` must be a JID.

```json
POST /api/whatsapp/groups/events {"account": "*", "since": "7d"}
→ {"events": [{"account": "principal", "id": "evt_wa_gm_…", …}, {"account": "n2", …}], "next_cursor": "…", "has_more": false}
```

`POST /api/whatsapp/accounts` (scope `whatsapp.accounts`) lists the accounts:
`id`, `label`, `default`, `paired`, `phone`, `state`, `connected_since`,
`last_message_at`, `detail`. Without `whatsapp.accounts` (on a route you
scoped otherwise), only accounts the client holds grants on are listed,
phone masked to its last 4 digits.

New errors: `404 unknown_account`, `503 not_connected` (the account exists
but is not connected: not paired, logged out, retrying).

**Events.** Every event names its account: `data.metadata.account` on
`whatsapp.message`, `data.account` on `whatsapp.group.members` and
`whatsapp.group.self`. A group two of your numbers are in is seen by both:

- `whatsapp.message` arrives once per account that publishes the chat, with
  different event ids. To keep one, dedupe by `chat_jid` plus the message
  `id`, which are the same in both.
- Message event ids now carry the account: `evt_wa_<account>_<msg id>`
  (`evt_wa_default_3EB0…` on an installation that never renamed its first
  number), where versions before accounts sent `evt_wa_<msg id>`. Events
  published before and after the upgrade are different messages, so dedupe
  by id keeps working; just don't parse the message id out of the event id
  (use `data.id`).
- `whatsapp.group.members` arrives once per account with the **same** event
  id: dedupe by id, as §6.2 already asks, and you keep one.
- Member hashes come from one installation key, so the same person has the
  same `member` on every account: someone leaving #12 (number 1) and joining
  #13 (number 2) shows up as one hash in both. This relies on WhatsApp giving
  both numbers the same identifier for the person (the LID, preferred, or the
  phone number); it does for LID-addressed groups.

