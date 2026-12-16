-- +goose Up
-- Agent proposals have no recipients until a Human confirms in the bound Direct Room.
CREATE TABLE wechat_bot_grants (
    id text PRIMARY KEY,
    tenant_id text NOT NULL,
    account_id text NOT NULL,
    human_id text NOT NULL,
    room_id text NOT NULL,
    agent_id text NOT NULL,
    runtime_agent_id text NOT NULL,
    native_account_id text NOT NULL,
    source_message_id text NOT NULL UNIQUE,
    proposal jsonb NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    state text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending','active','dismissed','revoked')),
    routine_id text,
    routine_revision bigint,
    authorized_at timestamptz,
    confirmation_hash text,
    withdrawal_hash text,
    targets jsonb NOT NULL DEFAULT '[]'::jsonb CHECK (jsonb_typeof(targets)='array' AND jsonb_array_length(targets)<=32),
    CHECK (state <> 'active' OR (
        routine_id IS NOT NULL AND routine_revision IS NOT NULL AND authorized_at IS NOT NULL
        AND confirmation_hash IS NOT NULL AND jsonb_array_length(targets)>0
        AND coalesce(proposal->>'mode','') IN ('text','digest')
    ))
);

CREATE UNIQUE INDEX wechat_bot_grants_active ON wechat_bot_grants (routine_id) WHERE state='active';
CREATE INDEX wechat_bot_grants_room ON wechat_bot_grants (room_id, created_at DESC)
    WHERE state IN ('pending','active');

-- A scheduled dispatch has no Native message, archive day, quote or incoming cursor.
-- It shares the existing single-consumer queue and per-part receipt protocol.
ALTER TABLE wechat_bot_events ALTER COLUMN native_message_id DROP NOT NULL;
ALTER TABLE wechat_bot_events ADD CONSTRAINT wechat_bot_schedule_origin CHECK (
    native_message_id IS NOT NULL OR (
        event_day IS NULL AND state <> 'archived' AND expires_at IS NOT NULL
        AND coalesce(event->>'origin','')='routine'
        AND coalesce(event->>'mode','') IN ('digest','text')
        AND event ?& ARRAY['grant_id','routine_id','due_at','target_name']
    )
);
CREATE INDEX wechat_bot_events_grant ON wechat_bot_events ((event->>'grant_id'), chat_id, seq DESC)
    WHERE native_message_id IS NULL;

CREATE VIEW wechat_bot_direct_binding AS
SELECT bot.*, peer.membership_epoch_id
FROM wechat_bot_binding bot
JOIN rooms room ON room.id=bot.room_id AND room.tenant_id=bot.tenant_id
    AND room.direct_human_actor_id=bot.human_id AND room.direct_agent_actor_id=bot.agent_id
    AND room.deleted_at IS NULL AND room.deletion_started_at IS NULL
JOIN actors owner ON owner.id=bot.human_id AND owner.tenant_id=bot.tenant_id
    AND owner.account_id=bot.account_id AND owner.kind='human'
JOIN active_room_members member ON member.room_id=room.id AND member.actor_id=owner.id
JOIN active_room_members peer ON peer.room_id=room.id AND peer.actor_id=bot.agent_id
JOIN agent_registrations registration ON registration.actor_id=bot.agent_id
    AND registration.agent_management_id=bot.runtime_agent_id
    AND registration.tenant_id=bot.tenant_id AND registration.status='active'
WHERE bot.connected;

CREATE VIEW wechat_bot_active_grants AS
SELECT g.*
FROM wechat_bot_grants g
JOIN wechat_bot_direct_binding bot USING
    (tenant_id, account_id, human_id, room_id, agent_id, runtime_agent_id, native_account_id)
JOIN room_reminders r ON r.id=g.routine_id AND r.tenant_id=g.tenant_id AND r.room_id=g.room_id
    AND r.revision=g.routine_revision AND r.enabled AND r.mention_actor_id=g.agent_id
    AND r.cadence_kind='daily' AND r.timezone=g.proposal->>'timezone'
    AND lpad(r.hour::text,2,'0')||':'||lpad(r.minute::text,2,'0')=g.proposal->>'time'
WHERE g.state='active' AND bot.enabled;

-- Check the current grant again on every scheduled read and send, including retries.
CREATE VIEW wechat_bot_authorized_jobs AS
SELECT j.source_key, (g.proposal->>'mode')::text AS mode, j.chat_id AS target_id,
       (j.event->>'target_name')::text AS target_name, coalesce(g.proposal->>'text','')::text AS fixed_text,
       (j.expires_at - interval '60 minutes')::timestamptz AS due_at, g.routine_id, g.id AS grant_id
FROM wechat_bot_events j
JOIN wechat_bot_active_grants g ON g.id=j.event->>'grant_id' AND g.routine_id=j.event->>'routine_id'
    AND g.proposal->>'mode'=j.event->>'mode'
    AND g.targets @> jsonb_build_array(jsonb_build_object('id',j.chat_id,'name',j.event->>'target_name'))
WHERE j.native_message_id IS NULL AND j.expires_at>now()
    AND j.expires_at - interval '60 minutes' BETWEEN g.authorized_at AND now()
    AND (g.proposal->>'mode'='digest' OR j.final_text=g.proposal->>'text');

-- +goose Down
-- Refuse a downgrade with scheduled jobs rather than discarding delivery receipts.
ALTER TABLE wechat_bot_events ALTER COLUMN native_message_id SET NOT NULL;
DROP VIEW wechat_bot_authorized_jobs;
DROP VIEW wechat_bot_active_grants;
DROP VIEW wechat_bot_direct_binding;
DROP INDEX wechat_bot_events_grant;
ALTER TABLE wechat_bot_events DROP CONSTRAINT wechat_bot_schedule_origin;
DROP TABLE wechat_bot_grants;
