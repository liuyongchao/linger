-- name: FindWeChatControlGrants :many
-- Do not pick a routine by its user-defined label or by an arbitrary first match.
SELECT g.id, g.routine_id::text AS routine_id, g.account_id, g.human_id
FROM wechat_bot_active_grants g
WHERE g.tenant_id=sqlc.arg(tenant_id)::text AND g.room_id=sqlc.arg(room_id)::text
    AND g.agent_id=sqlc.arg(agent_id)::text AND g.runtime_agent_id=sqlc.arg(runtime_agent_id)::text
    AND g.proposal->>'mode'=sqlc.arg(mode)::text
    AND (sqlc.arg(routine_id)::text='' OR g.routine_id=sqlc.arg(routine_id)::text)
LIMIT 2;

-- name: ListWeChatControlDay :many
-- Reconfirming the same recipients must not forget a delivery earlier today.
-- Keep every attempt, including one that is no longer the latest after a retry.
SELECT j.chat_id::text AS target_id, j.state, j.expires_at,
       EXISTS(SELECT 1 FROM wechat_bot_receipts part WHERE part.source_key=j.source_key) AS attempted
FROM wechat_bot_events j
JOIN wechat_bot_grants g ON g.id=j.event->>'grant_id'
JOIN wechat_bot_grants current_grant ON current_grant.id=sqlc.arg(grant_id)::text
  AND current_grant.tenant_id=g.tenant_id AND current_grant.routine_id=g.routine_id
  AND current_grant.agent_id=g.agent_id AND current_grant.native_account_id=g.native_account_id
  AND current_grant.proposal->>'mode'=g.proposal->>'mode'
  AND current_grant.proposal->>'text' IS NOT DISTINCT FROM g.proposal->>'text'
WHERE j.native_message_id IS NULL AND j.event->>'routine_id'=current_grant.routine_id
  AND j.expires_at>=sqlc.arg(start_expiry)::timestamptz AND j.expires_at<sqlc.arg(end_expiry)::timestamptz
ORDER BY j.seq;
