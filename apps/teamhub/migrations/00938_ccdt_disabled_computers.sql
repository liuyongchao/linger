-- +goose Up
-- A Computer its owner switched CCDT off for. It is not signed in to the
-- owner's service when it comes online or when the connection is saved.
CREATE TABLE ccdt_disabled_computers (
    tenant_id text NOT NULL,
    owner_actor_id text NOT NULL,
    computer_id text NOT NULL CHECK (computer_id ~ '^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$'),
    disabled_at timestamp with time zone DEFAULT now() NOT NULL,
    PRIMARY KEY (tenant_id, owner_actor_id, computer_id)
);

-- +goose Down
DROP TABLE ccdt_disabled_computers;
