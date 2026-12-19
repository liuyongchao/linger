-- +goose Up
CREATE TABLE IF NOT EXISTS personal_profile_translation_languages (
    tenant_id TEXT NOT NULL,
    owner_actor_id TEXT NOT NULL,
    language TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT 'pending',
    last_revision_id TEXT NOT NULL DEFAULT '',
    last_error_code TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, owner_actor_id, language),
    FOREIGN KEY (owner_actor_id, tenant_id) REFERENCES actors(id, tenant_id) ON DELETE CASCADE,
    CONSTRAINT personal_profile_translation_languages_status_check
        CHECK (status IN ('pending', 'ready', 'unavailable'))
);

CREATE TABLE IF NOT EXISTS personal_profile_field_translations (
    tenant_id TEXT NOT NULL,
    owner_actor_id TEXT NOT NULL,
    language TEXT NOT NULL,
    source_sha256 TEXT NOT NULL,
    translated_text TEXT NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, owner_actor_id, language, source_sha256),
    FOREIGN KEY (owner_actor_id, tenant_id) REFERENCES actors(id, tenant_id) ON DELETE CASCADE
);

-- +goose Down
DROP TABLE IF EXISTS personal_profile_field_translations;
DROP TABLE IF EXISTS personal_profile_translation_languages;
