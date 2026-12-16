//go:build integration_migration_history

package integration_test

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pressly/goose/v3"
)

func TestWebAccessCleanupMigrationPreservesRetiredSettings(t *testing.T) {
	ctx := context.Background()
	databaseURL := newEmptyDatabase(t, "web_access_cleanup")
	db := openMigrationTestDatabase(t, databaseURL)
	provider, err := goose.NewProvider(goose.DialectPostgres, db, os.DirFS(teamHubMigrationDirectory(t)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.UpTo(ctx, 928); err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	if _, err := pool.Exec(ctx, `
		INSERT INTO web_search_keys (backend, api_key_ciphertext, state) VALUES
			('you', '\x0102'::bytea, 'verified'),
			('tavily', '\x0304'::bytea, 'verified');
		INSERT INTO web_search_settings (singleton, default_backend) VALUES (true, 'duckduckgo');
	`); err != nil {
		t.Fatal(err)
	}

	if _, err := provider.UpTo(ctx, 930); err != nil {
		t.Fatal(err)
	}

	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM web_search_keys WHERE backend = 'you' AND api_key_ciphertext = '\x0102'::bytea`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("preserved you keys = %d, err = %v", count, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM web_search_keys WHERE backend = 'tavily'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("tavily rows remaining = %d, err = %v", count, err)
	}
	var defaultBackend string
	var allowProviderOpen bool
	if err := pool.QueryRow(ctx, `SELECT COALESCE(default_backend, ''), allow_provider_open FROM web_search_settings WHERE singleton`).Scan(&defaultBackend, &allowProviderOpen); err != nil {
		t.Fatal(err)
	}
	if defaultBackend != "duckduckgo" || allowProviderOpen {
		t.Fatalf("settings after up: default_backend=%q allow_provider_open=%v", defaultBackend, allowProviderOpen)
	}
	if _, err := pool.Exec(ctx, `UPDATE web_search_settings SET allow_provider_open = true WHERE singleton`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE web_search_keys SET api_key_ciphertext = '\x01'::bytea WHERE backend = 'you'`); err == nil {
		t.Fatal("expected CHECK constraint to reject retired 'you' backend")
	}
	if _, err := provider.DownTo(ctx, 928); err != nil {
		t.Fatalf("DownTo 928: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM web_search_keys WHERE backend = 'you' AND api_key_ciphertext = '\x0102'::bytea`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("restored you keys = %d, err = %v", count, err)
	}
	if _, err := provider.UpTo(ctx, 930); err != nil {
		t.Fatalf("re-Up: %v", err)
	}
}
