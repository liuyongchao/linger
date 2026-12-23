-- name: GetCcdtConnection :one
SELECT tenant_id, owner_actor_id, server_url, fingerprint, token_ciphertext, revision, updated_at
FROM ccdt_connections
WHERE tenant_id = $1 AND owner_actor_id = $2;

-- name: UpsertCcdtConnection :one
INSERT INTO ccdt_connections (tenant_id, owner_actor_id, server_url, fingerprint, token_ciphertext, revision)
VALUES ($1, $2, $3, $4, $5, 1)
ON CONFLICT (tenant_id, owner_actor_id) DO UPDATE SET
    server_url = excluded.server_url,
    fingerprint = excluded.fingerprint,
    token_ciphertext = excluded.token_ciphertext,
    revision = ccdt_connections.revision + 1,
    updated_at = now()
RETURNING tenant_id, owner_actor_id, server_url, fingerprint, token_ciphertext, revision, updated_at;

-- name: DeleteCcdtConnection :exec
DELETE FROM ccdt_connections WHERE tenant_id = $1 AND owner_actor_id = $2;

-- name: ListCcdtDisabledComputers :many
SELECT computer_id FROM ccdt_disabled_computers
WHERE tenant_id = $1 AND owner_actor_id = $2
ORDER BY computer_id;

-- name: DisableCcdtComputer :exec
INSERT INTO ccdt_disabled_computers (tenant_id, owner_actor_id, computer_id)
VALUES ($1, $2, $3)
ON CONFLICT (tenant_id, owner_actor_id, computer_id) DO NOTHING;

-- name: EnableCcdtComputer :exec
DELETE FROM ccdt_disabled_computers
WHERE tenant_id = $1 AND owner_actor_id = $2 AND computer_id = $3;
