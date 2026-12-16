-- name: GetWeChatBotOwnerBinding :one
SELECT tenant_id,account_id,human_id,room_id,agent_id,runtime_agent_id,native_account_id,enabled
FROM wechat_bot_direct_binding
WHERE tenant_id=$1 AND account_id=$2 AND human_id=$3 AND room_id=$4;

-- name: GetWeChatBotSingleInput :one
-- Channel posts use the owner's Human actor too. Their replay key commits with the
-- source Message, closing the gap before Channels records its message_id.
SELECT source.id
FROM wechat_bot_direct_binding bot
JOIN agent_execution_contexts execution ON execution.tenant_id=bot.tenant_id AND execution.room_id=bot.room_id
    AND execution.agent_actor_id=bot.agent_id AND execution.agent_management_id=bot.runtime_agent_id
    AND execution.context_kind='meta' AND execution.terminated_at IS NULL
    AND execution.membership_epoch_id=bot.membership_epoch_id
JOIN agent_local_runs run ON run.context_key=execution.context_key
JOIN agent_local_run_inputs relation ON relation.context_key=run.context_key AND relation.run_id=run.run_id
JOIN agent_runtime_inputs input ON input.context_key=relation.context_key AND input.input_id=relation.input_id
JOIN messages source ON source.id=input.source_message_id AND source.room_id=bot.room_id
    AND source.tenant_id=bot.tenant_id AND source.author_actor_id=bot.human_id
WHERE bot.enabled AND bot.tenant_id=sqlc.arg(tenant_id)::text AND bot.room_id=sqlc.arg(room_id)::text
  AND bot.agent_id=sqlc.arg(agent_id)::text AND bot.runtime_agent_id=sqlc.arg(runtime_agent_id)::text
  AND run.run_id=sqlc.arg(run_id)::text AND (NOT sqlc.arg(require_running)::boolean OR run.status='running')
  AND relation.relation='initial' AND input.source_kind IN ('inbox','trusted_turn')
  AND NOT EXISTS (SELECT 1 FROM agent_local_run_inputs other
                  WHERE other.run_id=run.run_id AND other.input_id<>input.input_id)
  AND (NOT (input.payload ? 'invocationMessageIds') OR input.payload->'invocationMessageIds' <@ jsonb_build_array(source.id))
  AND CASE WHEN sqlc.arg(scheduled)::boolean THEN
    source.message_kind='agent_runtime' AND bot.agent_id=ANY(source.mentioned_actor_ids)
    AND EXISTS (
        SELECT 1 FROM wechat_bot_events job
        JOIN wechat_bot_authorized_jobs valid ON valid.source_key=job.source_key
        WHERE job.message_id=source.id AND valid.routine_id=source.fired_routine_id
          AND valid.mode='digest' AND (job.run_id IS NULL OR job.run_id=run.run_id)
          AND job.state IN ('ready','claimed','published','delivering','delivered','uncertain')
    )
  ELSE
    source.message_kind='conversation' AND source.fired_routine_id IS NULL
    AND NOT EXISTS (SELECT 1 FROM wechat_bot_events WHERE message_id=source.id OR run_id=run.run_id)
    AND NOT EXISTS (SELECT 1 FROM command_replays replay
        WHERE replay.scope='account:'||bot.account_id AND replay.operation='createMessage:'||bot.room_id
          AND replay.key LIKE 'wx-channel-%' AND replay.resource_id=source.id)
  END;

-- name: ProposeWeChatBotGrant :one
INSERT INTO wechat_bot_grants (
    id,tenant_id,account_id,human_id,room_id,agent_id,runtime_agent_id,native_account_id,source_message_id,proposal
)
SELECT sqlc.arg(id)::text,bot.tenant_id,bot.account_id,bot.human_id,bot.room_id,bot.agent_id,
       bot.runtime_agent_id,bot.native_account_id,sqlc.arg(source_message_id)::text,sqlc.arg(proposal)::jsonb
FROM wechat_bot_direct_binding bot
WHERE bot.enabled AND bot.tenant_id=sqlc.arg(tenant_id)::text AND bot.room_id=sqlc.arg(room_id)::text
  AND bot.agent_id=sqlc.arg(agent_id)::text AND bot.runtime_agent_id=sqlc.arg(runtime_agent_id)::text
ON CONFLICT (source_message_id) DO UPDATE SET proposal=excluded.proposal
WHERE wechat_bot_grants.proposal=excluded.proposal AND wechat_bot_grants.state='pending'
  AND wechat_bot_grants.native_account_id=excluded.native_account_id
  AND wechat_bot_grants.runtime_agent_id=excluded.runtime_agent_id
  AND wechat_bot_grants.created_at>now()-interval '24 hours'
RETURNING id;

-- name: ListWeChatBotGrants :many
SELECT g.id, g.source_message_id, g.proposal, g.targets, g.routine_id, g.routine_revision,
       CASE WHEN g.state='pending' THEN 'pending'
            WHEN a.id IS NOT NULL THEN 'active' ELSE 'inactive' END::text AS state,
       coalesce((
           SELECT jsonb_agg(jsonb_build_object('target_id',e.chat_id,'state',e.state))
           FROM (
               SELECT DISTINCT ON (j.chat_id) j.chat_id,j.state
               FROM wechat_bot_events j
               WHERE j.native_message_id IS NULL AND j.event->>'grant_id'=g.id
                 AND g.targets @> jsonb_build_array(jsonb_build_object('id',j.chat_id))
               ORDER BY j.chat_id,j.seq DESC
           ) e
       ),'[]'::jsonb)::jsonb AS outcomes
FROM wechat_bot_grants g
JOIN wechat_bot_direct_binding bot USING
    (tenant_id,account_id,human_id,room_id,agent_id,runtime_agent_id,native_account_id)
LEFT JOIN wechat_bot_active_grants a ON a.id=g.id
WHERE g.tenant_id=sqlc.arg(tenant_id)::text AND g.account_id=sqlc.arg(account_id)::text
    AND g.human_id=sqlc.arg(human_id)::text AND g.room_id=sqlc.arg(room_id)::text
    AND (g.state='active' OR (g.state='pending' AND g.created_at>now()-interval '24 hours'))
ORDER BY (g.state='pending') DESC,g.created_at DESC LIMIT 200;

-- name: GetWeChatBotConsent :one
SELECT g.state,g.confirmation_hash
FROM wechat_bot_grants g
JOIN wechat_bot_direct_binding bot USING
    (tenant_id,account_id,human_id,room_id,agent_id,runtime_agent_id,native_account_id)
WHERE g.id=sqlc.arg(id)::text AND g.tenant_id=sqlc.arg(tenant_id)::text AND g.account_id=sqlc.arg(account_id)::text
  AND g.human_id=sqlc.arg(human_id)::text AND g.room_id=sqlc.arg(room_id)::text AND bot.enabled
  AND (g.state='active' OR (g.state='pending' AND g.created_at>now()-interval '24 hours'));

-- name: LockWeChatBotGrant :one
SELECT g.*, (g.created_at<=now()-interval '24 hours')::boolean AS expired
FROM wechat_bot_grants g
JOIN wechat_bot_direct_binding bot USING
    (tenant_id,account_id,human_id,room_id,agent_id,runtime_agent_id,native_account_id)
JOIN wechat_bot_binding b ON b.singleton=bot.singleton
WHERE g.id=sqlc.arg(id)::text AND g.tenant_id=sqlc.arg(tenant_id)::text
  AND g.account_id=sqlc.arg(account_id)::text AND g.human_id=sqlc.arg(human_id)::text
  AND g.room_id=sqlc.arg(room_id)::text AND g.native_account_id=sqlc.arg(native_account_id)::text
  AND g.agent_id=sqlc.arg(agent_id)::text AND g.runtime_agent_id=sqlc.arg(runtime_agent_id)::text
  AND (NOT sqlc.arg(require_enabled)::boolean OR b.enabled)
FOR UPDATE OF g,b;

-- name: ReplaceWeChatBotGrant :one
UPDATE wechat_bot_grants SET state='revoked'
WHERE routine_id=$1 AND state='active' RETURNING id;

-- name: ConfirmWeChatBotGrant :exec
UPDATE wechat_bot_grants SET state='active', authorized_at=clock_timestamp(),
    routine_id=sqlc.arg(routine_id)::text, routine_revision=sqlc.arg(routine_revision)::bigint,
    proposal=sqlc.arg(proposal)::jsonb, targets=sqlc.arg(targets)::jsonb, confirmation_hash=sqlc.arg(confirmation_hash)::text
WHERE id=sqlc.arg(id)::text AND state='pending';

-- name: WithdrawWeChatBotGrant :exec
UPDATE wechat_bot_grants SET state=sqlc.arg(state)::text,targets=sqlc.arg(targets)::jsonb,
    withdrawal_hash=sqlc.arg(withdrawal_hash)::text
WHERE id=sqlc.arg(id)::text;

-- name: CancelWeChatBotQueued :exec
UPDATE wechat_bot_events SET state='failed'
WHERE native_message_id IS NULL AND event->>'grant_id'=sqlc.arg(grant_id)::text
  AND state IN ('queued','ready','claimed','published')
  AND NOT (sqlc.arg(remaining)::jsonb @> jsonb_build_array(jsonb_build_object('id',chat_id)));

-- name: GetWeChatBotOccurrence :one
SELECT g.id,g.human_id,g.account_id,g.proposal,g.targets,(a.id IS NOT NULL AND a.authorized_at<=sqlc.arg(due_at)::timestamptz)::boolean AS admitted
FROM wechat_bot_grants g
LEFT JOIN wechat_bot_active_grants a ON a.id=g.id
WHERE g.routine_id=sqlc.arg(routine_id)::text AND g.state='active';

-- name: EnqueueWeChatBotOccurrence :exec
INSERT INTO wechat_bot_events (source_key,chat_id,event,expires_at,state,final_text,files)
VALUES (sqlc.arg(source_key)::text,sqlc.arg(chat_id)::text,sqlc.arg(event)::jsonb,sqlc.arg(expires_at)::timestamptz,
    sqlc.arg(state)::text,sqlc.narg(final_text)::text,'[]'::jsonb)
ON CONFLICT (source_key) DO NOTHING;

-- name: GetWeChatBotScheduledJob :one
SELECT j.state,j.message_id,j.run_id,j.published_message_id,j.files,j.final_text,valid.routine_id,
       (EXISTS (
           SELECT 1 FROM agent_local_runs run
           JOIN agent_execution_contexts execution ON execution.context_key=run.context_key
           WHERE execution.agent_actor_id=bot.agent_id AND execution.room_id=bot.room_id
             AND execution.membership_epoch_id=bot.membership_epoch_id
             AND run.status IN ('queued','running')
       ) OR EXISTS (
           SELECT 1 FROM wechat_bot_events other
           WHERE other.source_key<>j.source_key AND other.state IN ('ready','claimed')
             AND other.expires_at>now()
       ))::boolean AS busy,
       EXISTS (
           SELECT 1 FROM agent_runtime_inputs input
           JOIN agent_local_run_inputs relation USING (context_key,input_id)
           JOIN agent_local_runs run USING (context_key,run_id)
           WHERE input.source_message_id=j.message_id AND run.status IN ('succeeded','failed','canceled')
       ) AS terminal
FROM wechat_bot_authorized_jobs valid
JOIN wechat_bot_events j ON j.source_key=valid.source_key
JOIN wechat_bot_direct_binding bot ON bot.singleton=j.binding
WHERE valid.source_key=sqlc.arg(source_key)::text AND valid.mode='digest'
  AND bot.tenant_id=sqlc.arg(tenant_id)::text AND bot.account_id=sqlc.arg(account_id)::text
  AND bot.human_id=sqlc.arg(human_id)::text AND bot.room_id=sqlc.arg(room_id)::text
  AND bot.agent_id=sqlc.arg(agent_id)::text AND bot.runtime_agent_id=sqlc.arg(runtime_agent_id)::text;

-- name: SetWeChatBotWake :execrows
UPDATE wechat_bot_events SET message_id=sqlc.arg(message_id)::text,state='ready'
WHERE source_key=sqlc.arg(source_key)::text AND native_message_id IS NULL AND state='queued'
    AND EXISTS (SELECT 1 FROM wechat_bot_authorized_jobs WHERE source_key=sqlc.arg(source_key)::text);

-- name: FailUnpublishedWeChatBotWake :exec
UPDATE wechat_bot_events SET state='failed'
WHERE source_key=sqlc.arg(source_key)::text AND native_message_id IS NULL AND state IN ('ready','claimed');
