-- +goose Up
-- Keep sealed keys for rollback but reject writes to retired backends.
ALTER TABLE web_search_keys DROP CONSTRAINT web_search_keys_backend_check;
ALTER TABLE web_search_keys ADD CONSTRAINT web_search_keys_backend_check
    CHECK (backend IN ('tavily', 'brave', 'firecrawl', 'exa')) NOT VALID;

-- TeamHub treats retired defaults as unset. Keep the original constraint so
-- a change to allow_provider_open still works on a row with a legacy default.
ALTER TABLE web_search_settings
    ADD COLUMN allow_provider_open boolean NOT NULL DEFAULT false;

ALTER TABLE decisions DROP CONSTRAINT decisions_kind_check;
ALTER TABLE decisions ADD CONSTRAINT decisions_kind_check CHECK (kind = ANY (ARRAY[
    'connector_write', 'agent_change', 'question', 'runtime_permission', 'profile_setup_apps',
    'profile_setup_web_search', 'profile_setup_sources', 'connection_auth', 'provider_key',
    'browser_connection', 'room_creation', 'computer_permission', 'search_key'
]));

-- +goose Down
ALTER TABLE decisions DROP CONSTRAINT decisions_kind_check;
ALTER TABLE decisions ADD CONSTRAINT decisions_kind_check CHECK (kind = ANY (ARRAY[
    'connector_write', 'agent_change', 'question', 'runtime_permission', 'profile_setup_apps',
    'profile_setup_sources', 'connection_auth', 'provider_key', 'browser_connection',
    'room_creation', 'computer_permission', 'search_key'
])) NOT VALID;

ALTER TABLE web_search_settings DROP COLUMN allow_provider_open;

ALTER TABLE web_search_keys DROP CONSTRAINT web_search_keys_backend_check;
ALTER TABLE web_search_keys ADD CONSTRAINT web_search_keys_backend_check
    CHECK (backend IN ('you', 'tavily', 'brave', 'firecrawl', 'exa'));
