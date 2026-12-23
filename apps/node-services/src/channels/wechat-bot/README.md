# Native WeChat Bot

The Channels role uses the existing HTTP listener and one PostgreSQL-backed
receiver. TeamHub authenticates the owner and the Agent. The separate WeChat
ClawBot pairing still uses iLink. Native owns login, protocol and media on its
own HTTPS endpoint. The Agent's Computer still runs any Skills bound to it.

## Provision one account

1. Upgrade TeamHub through migration 00928. Use one active Channels replica
   with the shared Linger service credentials and `TEAMHUB_DATABASE_URL`.
   The database role needs read/write access to the binding, events and
   receipts tables, usage of the event sequence and read access to
   `wechat_bot_authorized_jobs`. TeamHub owns grants. Use a session-capable PostgreSQL
   connection for the receiver advisory lock.
2. Bind a dedicated private Room and the intended Agent. Ordinary replies
   need no communication Skill. For business tasks, install compatible Skills
   that use the authenticated Agent endpoint `/api/agent/v1/wechat-bot` for
   Run-scoped claim, same-chat archive and explicit publication. A Skill
   reading only a local queue cannot process server requests.
3. Pause and drain the previous receiver. Resolve any incomplete or uncertain
   sends and pending event, stop that receiver, and retain a consistent backup
   of its cursor, deduplication IDs, policy, archive and receipts. Never run
   two receivers against a single account. For a new account obtain a fresh
   Native event cursor before starting. Preserve historical archives separately.
4. Mount a private read-only JSON file and a trusted CA file in Node Services.
   Set `LINGER_WECHAT_BOT_CONFIG_FILE` to the JSON path. With this variable unset
   the bot is unavailable and allocates no worker or database connection.
   Absolute mount paths are recommended. Relative paths use the repository root.

| JSON field                                   | Value                                                                           |
| -------------------------------------------- | ------------------------------------------------------------------------------- |
| `tenant_id`, `account_id`, `human_id`        | Owner tenant, account and Human Actor IDs                                       |
| `room_id`, `agent_id`, `runtime_agent_id`    | Private Room, Agent Actor and Agent management IDs                              |
| `shared_room_id`                             | Optional authorized Room for forwarding only verified results                   |
| `native_base_url`, `native_account_id`       | HTTPS origin and exact Native account                                           |
| `native_token`, `native_ca_file`             | Native bearer and path to the trusted PEM certificate                           |
| `key_sha256`                                 | Lowercase SHA-256 digest of the separate random owner onboarding key            |
| `initial_cursor`, `initial_seen_message_ids` | Required opaque cursor and optional list of already archived Native message IDs |
| `migrated_wake`                              | Optional previous group wake settings for a migrated installation               |
| `initial_policy`                             | Optional complete `WeChatBotWakePolicy`, denies all when absent                 |
| `initial_connected`, `initial_enabled`       | Optional booleans, both default false. Enabling requires a connected owner      |
| `time_zone`                                  | Optional IANA archive day zone, defaults to `Asia/Shanghai`                     |

The file must remain outside source control and unreachable from Web and Skills.
Start Channels. In Settings > Channels, connect with the onboarding key,
verify wake permissions, then enable intake. Connection alone keeps intake off.
Initial values seed the database once. Pause intake and drain jobs, including
uncertain deliveries, before changing a Room or Agent in the file and restarting.
A new tenant, owner or Native account requires separate data migration.

## Recent recipients

The authenticated owner can request `directory` with `recent: true` to choose
recipients in the bound Direct Room. Channels joins the account's contact
remarks and nicknames to both group and direct threads by stable ID. Results
use the latest message timestamp, newest first. Named contacts without a
timestamp come last. No message content goes to the picker. System and
business threads, blocked contacts and ID-only labels are omitted. Omit
`recent` for the existing wake-policy directory.

## Owner-approved daily deliveries

In the bound Direct Room, ask the Agent to propose daily text or a digest.
The owner reviews names or selects recipients, time, time zone and content
before confirming. Only the authenticated owner can authorize or revoke.
Group wake policy and preview access stay separate from this permission.

The optional flexible setting allows the owner to run the same delivery
on demand, change its time or skip today's occurrence. Existing grants
remain schedule-only. TeamHub validates a single original owner message
for the Agent's `control` command. Generic Agent commands cannot edit a
bound Routine. A scheduled or manual delivery consumes the same local day
for each recipient. Makeup excludes confirmed and unresolved attempts.
An intentional repeat requires exact names from the approved list.
Channels still checks the same approved job before sending each part.

TeamHub enqueues one job per approved recipient and scheduled occurrence
of the existing Room Routine. Channels records no incoming message, quote
or archive checkpoint for this work. Fixed text goes directly to each
confirmed contact or group, exactly as approved. The Agent cannot change it.

For a digest, provision the bot's verified WeChat profile ID in
`migrated_wake.bot`. Each group gets its own Routine wake. The Skill uses
`scheduled_claim` for that Run, `scheduled_archive` for the returned group
and day in the archive time zone, then `scheduled_publish` with empty text
and PNG attachments for automatic image delivery. Channels validates
downloaded bytes and hashes. No ordinary reply or shared Room forwarding
can replace the publication.

Channels checks the current binding, scope and Routine revision for each
read, publication and outgoing part. Pausing, revoking, changing the
Routine or exceeding the one-hour window prevents new sends. Resume known
receipts and quarantine missing ones using the same rules as incoming replies.

## Read-only group previews

In the owner's Direct Room, mention the provisioned Agent using the Linger
mention picker and supply the exact authorized group name and an optional
calendar day. The digest Skill resolves the name against manually approved
groups on the Computer. The server accepts the resulting Native group ID,
never a display name. The owner must also grant `allowDigestPreview: true`
on that specific group in the existing versioned policy. The wildcard cannot
grant history access. Removing this flag revokes access without changing wake
permissions. Leave it unset for groups that do not need this feature.

The Agent endpoint accepts `action: preview`, `group`, `day` and an optional
`after` cursor. A single active owner input must explicitly reference this
Agent. Text from WeChat, mixed inputs and another Room cannot initiate a
preview. The channel must be enabled. Each page rechecks the most recent
active mention of the account on that day against current sender and group
policy. Missing or ambiguous targets are rejected. The response contains
the mention event and a page of that group's archive, without a delivery
key. Return verified cards in the requesting Room only. Never reuse a
preview for a WeChat publication.

## Compare a digest with Native history

Fetch the archive as usual. Request a second stream with the same `preview`
or `archive` parameters and `after` set to `native:v1`. Pass each returned
`next` as `after` until it is absent, even on empty pages. The Skill merges
the two streams by `msg_id`. A live read requires a claimed group request
and the day of its trigger in the configured time zone.

Channels checks permission before and after each Native read. Continuations
belong to one Run, source, policy revision, group, day and Native snapshot.
If a view expires, coverage is partial or the channel restarts, discard the
incomplete read and start a fresh comparison. Native lists only messages
saved on that account. The comparison never enqueues messages, writes to
the archive or moves the receiver cursor.

## Ordinary replies

Send each intended reply as a separate final Room message. Mark progress
as continuing. TeamHub resolves all final messages in presentation order
from one successful foreground Run with one source input. Each quote must
identify that input. Ambiguous turns, intervening Human inputs, continuing
messages and private assistant output cannot become ordinary replies.
Channels opts in with `multiple: true` on resolve. Older clients can
resolve only a single final message.

Intake, Room turns and WeChat sends progress independently. Ordinary
messages keep arrival order. Group and sender identifiers remain internal.
Routing and permission checks use the original event. The Agent shares one Room.

Each Room message contributes its text followed by its attachments.
Text excludes generated file labels and keeps paragraph breaks. Images use
image delivery and other attachments use file delivery. Explicit Skill
receipts keep their own delivery choices. Single replies keep the legacy
file array. A batch stores the first file array and `additional_replies`
together in the existing JSON manifest. TeamHub revalidates every message
and file before forwarding. Receipts use the input key and part index.
Transient receipt reads retry without submitting a second send.

Upgrade TeamHub before Channels. An older TeamHub cannot resolve ordinary
replies. Keep explicit Skill publication available until both are upgraded.
To roll back, pause intake and drain accepted work before reverting Channels.

For an existing installation, `migrated_wake` can retain the previous group
grantor (`sender`), bot ID (`bot`), configured mention tokens (`aliases`), and
exact command lists by group ID (`commands`). These triggers apply only to
that sender in an allowed group with no explicit mention setting. An explicit
mention requirement takes precedence. Without a scheduled digest or migrated
wake settings, omit this field.

## Recovery and verification

Every event advances its cursor only with a durable archive or deduplication
decision. Paused events stay archived and never replay. A missing, invalid or
expired cursor requires reconciliation with Native before resuming. Do not
reset it to the newest event. Accepted ordinary replies drain while paused. Revocation
is rechecked before posting, forwarding and sending. The source, Run,
published reply and attachment hashes must match. Known receipts can resume
polling. An unresolved send remains `uncertain` and requires manual Native
receipt reconciliation before retry or rollback.

Run `pnpm --filter @linger/node-services exec vitest run tests/channels`.
For database coverage set `MEMORY_SOURCE_TEST_DATABASE_URL` to a disposable,
migrated localhost `memory_source_test` database. The test uses a dedicated
schema and fake Native endpoints. It does not send real WeChat messages.

## Reply failures

When the reply to an incoming message is dropped or its arrival cannot be
confirmed, the channel logs the status, reason code and job identifiers, then
sends `delivery_failed` to TeamHub, which writes one Room notice in the bound
Direct Room. Logs and notices never carry chat text or credentials. A notice
that cannot be delivered is logged and not retried. Scheduled pushes answer no
message and get no notice.
