-- +goose Up
-- A single operator-provisioned Native account. Credentials stay in the mounted
-- secret file. Changes to the destination identity require an explicit cutover.
CREATE TABLE wechat_bot_binding (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    tenant_id text NOT NULL,
    account_id text NOT NULL,
    human_id text NOT NULL,
    room_id text NOT NULL,
    agent_id text NOT NULL,
    runtime_agent_id text NOT NULL,
    shared_room_id text NOT NULL DEFAULT '',
    native_account_id text NOT NULL,
    connected boolean NOT NULL DEFAULT false,
    enabled boolean NOT NULL DEFAULT false CHECK (NOT enabled OR connected),
    policy jsonb NOT NULL,
    revision bigint NOT NULL DEFAULT 1,
    event_cursor text NOT NULL CHECK (event_cursor <> ''),
    last_send_at timestamptz
);

-- Migrated deduplication IDs have no event body. Archived messages are never
-- reconsidered for admission when intake resumes or a policy changes.
CREATE TABLE wechat_bot_events (
    seq bigserial PRIMARY KEY,
    binding boolean NOT NULL DEFAULT true REFERENCES wechat_bot_binding(singleton) ON DELETE RESTRICT,
    native_message_id text NOT NULL UNIQUE,
    chat_id text,
    event_day date,
    event jsonb,
    received_at timestamptz NOT NULL DEFAULT now(),
    intake_paused boolean NOT NULL DEFAULT false,
    source_key text UNIQUE,
    state text NOT NULL CHECK (state IN ('archived', 'queued', 'ready', 'claimed', 'published', 'delivering', 'delivered', 'uncertain', 'failed')),
    expires_at timestamptz,
    message_id text UNIQUE,
    run_id text UNIQUE,
    published_message_id text UNIQUE,
    final_text text,
    files jsonb,
    CHECK (state = 'archived' OR (event IS NOT NULL AND chat_id IS NOT NULL AND source_key IS NOT NULL))
);

CREATE INDEX wechat_bot_events_archive ON wechat_bot_events (chat_id, event_day, seq);
CREATE INDEX wechat_bot_events_pending ON wechat_bot_events (seq)
    WHERE state IN ('queued', 'ready', 'claimed', 'published', 'delivering');

-- Persist intent before sending each part. A crash with no receipt must not
-- initiate a second send. A known receipt can safely resume status polling.
CREATE TABLE wechat_bot_receipts (
    source_key text NOT NULL REFERENCES wechat_bot_events(source_key) ON DELETE RESTRICT,
    part integer NOT NULL CHECK (part >= 0),
    native_id text,
    confirmed boolean NOT NULL DEFAULT false,
    PRIMARY KEY (source_key, part)
);

-- +goose Down
DROP TABLE wechat_bot_receipts;
DROP TABLE wechat_bot_events;
DROP TABLE wechat_bot_binding;
