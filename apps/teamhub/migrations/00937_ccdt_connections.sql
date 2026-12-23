-- +goose Up
-- CCDT runs an Agent through the ccdt bundled with Linger, signed in to the
-- CC Desk Tunnel service its owner saved once. The credential is sealed with
-- TEAMHUB_SECRET_ENCRYPTION_KEY and handed only to the owner's Computers.
CREATE TABLE ccdt_connections (
    tenant_id text NOT NULL,
    owner_actor_id text NOT NULL,
    server_url text NOT NULL CHECK (server_url ~ '^wss://' AND char_length(server_url) <= 512),
    fingerprint text NOT NULL CHECK (char_length(fingerprint) BETWEEN 1 AND 200),
    token_ciphertext bytea NOT NULL,
    revision bigint NOT NULL CHECK (revision > 0),
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    PRIMARY KEY (tenant_id, owner_actor_id)
);

LOCK TABLE agent_registrations IN ACCESS EXCLUSIVE MODE;
ALTER TABLE agent_registrations DROP CONSTRAINT agent_registrations_placement_check;
ALTER TABLE agent_registrations ADD CONSTRAINT agent_registrations_placement_check CHECK (
    status = 'revoked'
    OR (
        computer_id IS NOT NULL
        AND computer_id ~ '^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$'
        AND local_runtime_type IS NOT NULL
        AND local_runtime_type = ANY (ARRAY['codex', 'claude', 'pi', 'antigravity', 'ccdt'])
        AND workspace_grant_id IS NOT NULL
        AND workspace_grant_id ~ '^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$'
    )
);

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM agent_registrations
        WHERE status <> 'revoked' AND local_runtime_type = 'ccdt'
    ) THEN
        RAISE EXCEPTION 'switch CCDT Agents to another runtime before downgrading';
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
DROP TABLE ccdt_connections;
