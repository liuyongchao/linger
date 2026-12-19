package integration_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/personalprofile"
)

func TestPersonalProfileTranslationOwnership(t *testing.T) {
	allowParallelIntegrationTest(t)
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, newIntegrationDatabaseWithoutSkills(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	_, err = pool.Exec(ctx, `
		INSERT INTO actors(id,tenant_id,kind,display_name)
		VALUES ('profile_reader','tenant_acme','human','Profile reader');
		INSERT INTO personal_profile_translation_languages(tenant_id,owner_actor_id,language)
		VALUES ('tenant_acme','profile_reader','fr');
		INSERT INTO personal_profile_field_translations(tenant_id,owner_actor_id,language,source_sha256,translated_text)
		VALUES ('tenant_acme','profile_reader','fr','source','Bonjour');
		DELETE FROM actors WHERE id='profile_reader' AND tenant_id='tenant_acme';`)
	if err != nil {
		t.Fatal(err)
	}
	var remaining int
	if err := pool.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM personal_profile_translation_languages WHERE owner_actor_id='profile_reader') +
		       (SELECT count(*) FROM personal_profile_field_translations WHERE owner_actor_id='profile_reader')`).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Errorf("deleted owner left %d translation records", remaining)
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO personal_profile_translation_languages(tenant_id,owner_actor_id,language)
		VALUES ('tenant_acme','profile_reader','fr')`)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23503" {
		t.Fatalf("expected a foreign key violation for a missing owner, got %v", err)
	}
}

func TestPersonalProfileTranslationGlossaryUsesOnlyTheOwnersWiki(t *testing.T) {
	allowParallelIntegrationTest(t)
	var glossary []string
	fixture := newTranslationFixture(t, func(_ context.Context, request personalprofile.TranslationRequest) (map[string]string, error) {
		glossary = request.Glossary
		result := make(map[string]string)
		for _, item := range request.Items {
			result[item.ID] = item.Text
		}
		return result, nil
	})
	_, err := fixture.pool.Exec(t.Context(), `
		INSERT INTO actors(id, tenant_id, kind, display_name)
		VALUES ('profile_neighbor','tenant_acme','human','Other reader');
		INSERT INTO personal_wikis(id, tenant_id, owner_actor_id)
		VALUES ('first_wiki','tenant_acme','actor_acme_alice'), ('other_wiki','tenant_acme','profile_neighbor');
		WITH pages(wiki_id, page_key, title) AS (VALUES
			('first_wiki','contacts/ada.md','Ada'),
			('first_wiki','clients/north.md','North'),
			('first_wiki','projects/atlas.md','Atlas'),
			('first_wiki','contacts/index.md','Contacts'),
			('first_wiki','sessions/today.md','Meeting'),
			('other_wiki','contacts/private.md','Other contact')
		), docs AS (
			INSERT INTO documents(id, tenant_id, title, format, owner_actor_id, owner_actor_kind, creator_actor_id, creator_actor_kind, status)
			SELECT 'doc_'||p.title, w.tenant_id, p.title, 'markdown', w.owner_actor_id, 'human', w.owner_actor_id, 'human', 'active'
			FROM pages p JOIN personal_wikis w ON w.id = p.wiki_id
			RETURNING id, title, tenant_id
		), bindings AS (
			INSERT INTO document_context_bindings(id, tenant_id, document_id, binding_kind, wiki_id, status, role)
			SELECT 'binding_'||d.id, d.tenant_id, d.id, 'wiki_page', p.wiki_id, 'active', 'viewer'
			FROM pages p JOIN docs d USING(title)
			RETURNING wiki_id, tenant_id, document_id
		)
		INSERT INTO document_wiki_pages(wiki_id, tenant_id, page_key, document_id)
		SELECT p.wiki_id, b.tenant_id, p.page_key, b.document_id FROM pages p
		JOIN bindings b ON b.wiki_id = p.wiki_id AND b.document_id = 'doc_'||p.title`)
	if err != nil {
		t.Fatal(err)
	}
	fixture.publish(t, "", testProfileDocument("Avery", "Coordinates projects."))
	fixture.read(t)
	fixture.run(t)
	slices.Sort(glossary)
	if !slices.Equal(glossary, []string{"Ada", "Atlas", "North"}) {
		t.Fatalf("unexpected translation glossary %q", glossary)
	}
}
