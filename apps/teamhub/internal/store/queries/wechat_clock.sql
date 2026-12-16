-- name: UpdateWeChatGrantClock :one
UPDATE wechat_bot_grants
SET routine_revision=sqlc.arg(revision)::bigint,
    proposal=jsonb_set(proposal - 'skipped_on','{time}',to_jsonb(sqlc.arg(clock)::text),false)
        || CASE WHEN sqlc.arg(skipped_on)::text='' THEN '{}'::jsonb
                ELSE jsonb_build_object('skipped_on',sqlc.arg(skipped_on)::text) END
WHERE id=sqlc.arg(grant_id)::text
  AND routine_id=sqlc.arg(routine_id)::text
  AND routine_revision=sqlc.arg(expected_revision)::bigint
  AND state='active' AND proposal @> '{"flexible":true}'::jsonb
RETURNING human_id;

-- name: HasFlexibleWeChatClock :one
SELECT EXISTS (
    SELECT 1 FROM wechat_bot_grants
    WHERE routine_id=sqlc.arg(routine_id)::text
      AND routine_revision=sqlc.arg(revision)::bigint
      AND state='active' AND proposal @> '{"flexible":true}'::jsonb
);
