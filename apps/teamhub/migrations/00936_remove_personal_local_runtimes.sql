-- +goose Up
-- Personal deployments once allowed the FreeHand (00926) and CCDT (00935)
-- local runtimes. Restore the upstream runtime list; refuse to run while an
-- active Agent still uses either runtime so no placement is silently broken.
LOCK TABLE agent_registrations IN ACCESS EXCLUSIVE MODE;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM agent_registrations
        WHERE status <> 'revoked' AND local_runtime_type IN ('freehand', 'ccdt')
    ) THEN
        RAISE EXCEPTION 'switch FreeHand and CCDT Agents to another runtime before upgrading';
    END IF;
END
$$;
-- +goose StatementEnd
ALTER TABLE agent_registrations DROP CONSTRAINT agent_registrations_placement_check;
ALTER TABLE agent_registrations ADD CONSTRAINT agent_registrations_placement_check CHECK (
    status = 'revoked'
    OR (
        computer_id IS NOT NULL
        AND computer_id ~ '^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$'
        AND local_runtime_type IS NOT NULL
        AND local_runtime_type = ANY (ARRAY['codex', 'claude', 'pi', 'antigravity'])
        AND workspace_grant_id IS NOT NULL
        AND workspace_grant_id ~ '^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$'
    )
);

-- +goose Down
SELECT 1;
