-- name: GetWeChatBotJob :one
-- Intake may be paused while accepted work is still delivering.
SELECT job.state, job.message_id, job.run_id, job.published_message_id,
       job.final_text, job.files, bot.shared_room_id,
       (EXISTS (
           SELECT 1 FROM agent_local_runs run
           JOIN agent_execution_contexts execution ON execution.context_key=run.context_key
           WHERE execution.agent_actor_id=bot.agent_id AND execution.room_id=bot.room_id
             AND execution.membership_epoch_id=peer.membership_epoch_id
             AND run.status IN ('queued','running')
       ) OR EXISTS (
           SELECT 1 FROM wechat_bot_events scheduled
           WHERE scheduled.native_message_id IS NULL AND scheduled.state IN ('ready','claimed')
             AND scheduled.expires_at>now()
       ))::boolean AS busy
FROM wechat_bot_binding bot
JOIN wechat_bot_events job ON job.binding=bot.singleton AND job.native_message_id IS NOT NULL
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
WHERE bot.connected AND bot.tenant_id=sqlc.arg(tenant_id)::text
    AND bot.account_id=sqlc.arg(account_id)::text AND bot.human_id=sqlc.arg(human_id)::text
    AND bot.room_id=sqlc.arg(room_id)::text AND bot.agent_id=sqlc.arg(agent_id)::text
    AND bot.runtime_agent_id=sqlc.arg(runtime_agent_id)::text
    AND job.source_key=sqlc.arg(source_key)::text;

-- name: ListWeChatBotRunSources :many
-- A caller-provided Run ID is only a selector. The active Room membership,
-- Run inputs and Human author establish which Messages this Agent received.
SELECT DISTINCT source.id
FROM agent_local_runs run
JOIN agent_execution_contexts execution ON execution.context_key=run.context_key
JOIN active_room_members member ON member.room_id=execution.room_id
    AND member.actor_id=execution.agent_actor_id AND member.membership_epoch_id=execution.membership_epoch_id
JOIN rooms room ON room.id=execution.room_id AND room.tenant_id=execution.tenant_id
    AND room.direct_agent_actor_id=execution.agent_actor_id
    AND room.deleted_at IS NULL AND room.deletion_started_at IS NULL
JOIN agent_local_run_inputs relation ON relation.run_id=run.run_id AND relation.context_key=run.context_key
JOIN agent_runtime_inputs input ON input.context_key=relation.context_key AND input.input_id=relation.input_id
JOIN messages source ON source.id=input.source_message_id AND source.room_id=room.id
    AND source.tenant_id=room.tenant_id AND source.author_actor_id=room.direct_human_actor_id
    AND source.message_kind='conversation'
WHERE run.run_id=sqlc.arg(run_id)::text AND (NOT sqlc.arg(require_running)::boolean OR run.status='running')
    AND execution.tenant_id=sqlc.arg(tenant_id)::text AND execution.room_id=sqlc.arg(room_id)::text
    AND execution.agent_actor_id=sqlc.arg(agent_actor_id)::text
    AND execution.agent_management_id=sqlc.arg(runtime_agent_id)::text
    AND execution.context_kind='meta' AND execution.terminated_at IS NULL
ORDER BY source.id;

-- name: GetWeChatBotReply :one
SELECT message.segments, jsonb_array_length(message.attachments)::integer AS file_count
FROM messages message
WHERE message.id=sqlc.arg(message_id)::text AND message.room_id=sqlc.arg(room_id)::text
    AND message.tenant_id=sqlc.arg(tenant_id)::text AND message.author_actor_id=sqlc.arg(agent_actor_id)::text
    AND message.local_run_id=sqlc.arg(run_id)::text AND message.reply_to_message_id=sqlc.arg(source_id)::text
    AND message.message_kind='conversation' AND NOT message.continues;

-- name: ListWeChatBotCompletions :many
-- Keep every final output in presentation order, including failed joins.
-- The caller rejects the whole turn if any output or Run is ambiguous.
SELECT run.run_id, run.status,
       coalesce(message.id, '')::text AS reply_id, message.segments,
       coalesce(jsonb_array_length(message.attachments), 0)::integer AS file_count
FROM messages source
JOIN rooms room ON room.id=source.room_id AND room.tenant_id=source.tenant_id
    AND room.direct_human_actor_id=source.author_actor_id
    AND room.deleted_at IS NULL AND room.deletion_started_at IS NULL
JOIN active_room_members member ON member.room_id=room.id AND member.actor_id=room.direct_agent_actor_id
JOIN agent_execution_contexts execution ON execution.room_id=room.id AND execution.tenant_id=room.tenant_id
    AND execution.agent_actor_id=member.actor_id AND execution.membership_epoch_id=member.membership_epoch_id
    AND execution.context_kind='meta' AND execution.terminated_at IS NULL
JOIN agent_runtime_inputs input ON input.context_key=execution.context_key AND input.source_message_id=source.id
JOIN agent_local_run_inputs relation ON relation.context_key=input.context_key AND relation.input_id=input.input_id
JOIN agent_local_runs run ON run.run_id=relation.run_id AND run.context_key=execution.context_key
    AND run.status_room_id=room.id
LEFT JOIN agent_runtime_status_events output ON output.local_run_id=run.run_id
    AND run.status='succeeded' AND output.event_type='presentation.output_created'
    AND output.payload->>'surface'='room_timeline' AND output.payload->>'output_kind'='message'
    AND NOT coalesce((output.payload->>'continues')::boolean,false)
LEFT JOIN messages message ON message.id=output.message_id AND message.id=output.payload->>'output_id'
    AND message.room_id=room.id AND message.tenant_id=room.tenant_id AND message.local_run_id=run.run_id
    AND message.author_actor_id=member.actor_id AND message.message_kind='conversation' AND NOT message.continues
    AND (message.reply_to_message_id IS NULL OR message.reply_to_message_id=source.id)
    AND agent_local_run_effective_visibility_kind(run.run_id,run.visibility_kind)='foreground'
    AND relation.relation='initial' AND input.source_kind IN ('inbox','trusted_turn')
    AND (NOT (input.payload ? 'invocationMessageIds') OR input.payload->'invocationMessageIds' <@ jsonb_build_array(source.id))
    AND NOT EXISTS (
        SELECT 1 FROM agent_local_run_inputs other
        WHERE other.run_id=run.run_id AND other.input_id<>input.input_id
    )
    AND NOT EXISTS (
        SELECT 1 FROM messages extra WHERE extra.room_id=room.id AND extra.author_actor_id=source.author_actor_id
          AND extra.message_kind='conversation' AND extra.created_at>source.created_at AND extra.created_at<=message.created_at
    )
WHERE source.id=sqlc.arg(source_id)::text AND source.message_kind='conversation'
    AND room.id=sqlc.arg(room_id)::text AND room.tenant_id=sqlc.arg(tenant_id)::text
    AND member.actor_id=sqlc.arg(agent_actor_id)::text AND execution.agent_management_id=sqlc.arg(runtime_agent_id)::text
ORDER BY run.run_id, output.event_ordinal;

-- name: GetWeChatBotFailedJob :one
SELECT job.chat_id,
       EXISTS (
           SELECT 1 FROM messages notice
           WHERE notice.room_id=room.id AND notice.message_kind='room_notice'
             AND notice.notice->>'type'='wechat_delivery_failed'
             AND notice.notice->>'delivery_id'=job.source_key
       )::boolean AS announced
FROM wechat_bot_binding bot
JOIN wechat_bot_events job ON job.binding=bot.singleton AND job.native_message_id IS NOT NULL
JOIN rooms room ON room.id=bot.room_id AND room.tenant_id=bot.tenant_id
    AND room.direct_human_actor_id=bot.human_id AND room.direct_agent_actor_id=bot.agent_id
    AND room.deleted_at IS NULL AND room.deletion_started_at IS NULL
JOIN actors owner ON owner.id=bot.human_id AND owner.tenant_id=bot.tenant_id
    AND owner.account_id=bot.account_id AND owner.kind='human'
WHERE bot.tenant_id=sqlc.arg(tenant_id)::text AND bot.account_id=sqlc.arg(account_id)::text
    AND bot.human_id=sqlc.arg(human_id)::text AND bot.room_id=sqlc.arg(room_id)::text
    AND bot.agent_id=sqlc.arg(agent_id)::text AND bot.runtime_agent_id=sqlc.arg(runtime_agent_id)::text
    AND job.source_key=sqlc.arg(source_key)::text AND job.state IN ('failed','uncertain');
