-- name: QueueSavedProfileTranslationLanguages :many
UPDATE personal_profile_translation_languages
SET status = 'pending', last_revision_id = $3, last_error_code = '', updated_at = now()
WHERE tenant_id = $1 AND owner_actor_id = $2
RETURNING language;

-- name: GetProfileTranslationState :one
SELECT status, last_revision_id,
       (updated_at > now() - make_interval(secs => sqlc.arg(cooldown_seconds)::double precision))::boolean AS cooling_down
FROM personal_profile_translation_languages
WHERE tenant_id = sqlc.arg(tenant_id)
  AND owner_actor_id = sqlc.arg(owner_actor_id)
  AND language = sqlc.arg(language)
FOR UPDATE;

-- name: UpsertProfileTranslationState :exec
INSERT INTO personal_profile_translation_languages AS current_state
    (tenant_id, owner_actor_id, language, status, last_revision_id, last_error_code)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (tenant_id, owner_actor_id, language) DO UPDATE
SET status = excluded.status,
    last_revision_id = excluded.last_revision_id,
    last_error_code = excluded.last_error_code,
    updated_at = now()
WHERE (current_state.status, current_state.last_revision_id, current_state.last_error_code)
      IS DISTINCT FROM (excluded.status, excluded.last_revision_id, excluded.last_error_code);

-- name: ListProfileFieldTranslations :many
SELECT source_sha256, translated_text
FROM personal_profile_field_translations
WHERE tenant_id = $1 AND owner_actor_id = $2 AND language = $3
  AND source_sha256 = ANY(sqlc.arg(source_hashes)::text[]);

-- name: SaveProfileFieldTranslation :exec
INSERT INTO personal_profile_field_translations
    (tenant_id, owner_actor_id, language, source_sha256, translated_text)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (tenant_id, owner_actor_id, language, source_sha256) DO UPDATE
SET translated_text = excluded.translated_text, updated_at = now();

-- name: PruneProfileFieldTranslations :exec
DELETE FROM personal_profile_field_translations
WHERE tenant_id = $1 AND owner_actor_id = $2
  AND NOT (source_sha256 = ANY(sqlc.arg(source_hashes)::text[]));

-- name: ListProfileTranslationGlossary :many
SELECT d.title
FROM personal_wikis w
JOIN document_wiki_pages p ON p.wiki_id = w.id AND p.tenant_id = w.tenant_id
JOIN documents d ON d.id = p.document_id AND d.tenant_id = p.tenant_id
WHERE w.tenant_id = $1 AND w.owner_actor_id = $2 AND w.deleted_at IS NULL
  AND d.status = 'active'
  AND (p.page_key LIKE 'contacts/%' OR p.page_key LIKE 'clients/%' OR p.page_key LIKE 'projects/%')
  AND p.page_key NOT LIKE '%/index.md'
ORDER BY d.updated_at DESC, d.id
LIMIT sqlc.arg(term_limit)::integer;
