package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/app"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/config"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/personalprofile"
)

// translatingProfileGenerator generates a fixed Profile and translates each
// field by prefixing the target language, or fails while fail is set.
type translatingProfileGenerator struct {
	mu      sync.Mutex
	profile personalprofile.Document
	fail    bool
	batches []int
}

func (g *translatingProfileGenerator) Generate(context.Context, personalprofile.GenerationRequest) (personalprofile.GenerationResult, error) {
	return personalprofile.GenerationResult{Profile: g.profile}, nil
}

func (g *translatingProfileGenerator) Translate(_ context.Context, input personalprofile.TranslationRequest) (map[string]string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.batches = append(g.batches, len(input.Items))
	if g.fail {
		return nil, errors.New("model invocation rate limited")
	}
	out := make(map[string]string, len(input.Items))
	for _, item := range input.Items {
		out[item.ID] = "[" + input.TargetLanguage + "] " + item.Text
	}
	return out, nil
}

// A non-English reader asks for the Profile in their language: the English
// Revision stays unchanged, the translation is queued, a failed attempt stays
// unavailable only for its cool-down, and a retry translates every field in
// bounded batches.
func TestPersonalProfileDisplayTranslation(t *testing.T) {
	allowParallelIntegrationTest(t)
	ctx := t.Context()
	databaseURL := newIntegrationDatabase(t)
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	facts := make([]string, 25)
	for i := range facts {
		facts[i] = fmt.Sprintf("Avery reviewed design proposal %d.", i+1)
	}
	// Spread the facts over two modules: a module holds at most 20 points.
	profile := testProfileDocument("Avery", facts[:12]...)
	for _, fact := range facts[12:] {
		profile.WorkingStyle.Points = append(profile.WorkingStyle.Points, personalprofile.Point{Title: "Source", Text: fact})
	}
	generator := &translatingProfileGenerator{profile: profile, fail: true}
	application, err := newTestApp(ctx, config.ForTest(func(c *config.Config) {
		c.DatabaseURL = databaseURL
		c.SessionTTL = time.Hour
		c.CookieName = "teamhub_session"
		c.ArtifactStorageRoot = t.TempDir()
		c.ArtifactMaxBytes = 2 << 20
		c.PersonalProfileTranslation = true
	}), withPersonalProfileGenerator(generator), skipping(app.PersonalProfileJobs))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(application.Close)
	server := httptest.NewServer(application.Handler())
	registerIntegrationServerCleanup(t, server)
	env := &testEnv{t: t, databaseURL: databaseURL, pool: pool, server: server}
	alice := env.login("alice", alicePassword)
	status, _, body := env.request(alice, http.MethodPost, "/v0/tenants/tenant_acme/personal-profile-generations", map[string]any{"sources": []map[string]any{{"kind": "external_ai_summary", "summary": "Avery coordinates design reviews."}}}, "profile-translation-source")
	if status != http.StatusCreated {
		t.Fatalf("create=%d %s", status, body)
	}
	if err = runJobsOnce(ctx, pool, application.AddPersonalProfileWorkers, "personal_profile.generation"); err != nil {
		t.Fatal(err)
	}

	type profileResponse struct {
		Current struct {
			Profile struct {
				Background struct {
					Overview string `json:"overview"`
				} `json:"background"`
			} `json:"profile"`
		} `json:"current"`
		Translation *struct {
			Language string `json:"language"`
			Status   string `json:"status"`
			Profile  *struct {
				Name       string `json:"name"`
				Background struct {
					Overview string `json:"overview"`
				} `json:"background"`
			} `json:"profile"`
		} `json:"translation"`
	}
	read := func(query string) profileResponse {
		t.Helper()
		status, _, body := env.request(alice, http.MethodGet, "/v0/tenants/tenant_acme/personal-profile"+query, nil, "")
		if status != http.StatusOK {
			t.Fatalf("read%s=%d %s", query, status, body)
		}
		var decoded profileResponse
		if err := json.Unmarshal(body, &decoded); err != nil {
			t.Fatal(err)
		}
		return decoded
	}
	translate := func() {
		t.Helper()
		if err := runJobsOnce(ctx, pool, application.AddPersonalProfileWorkers, "personal_profile.translate"); err != nil {
			t.Fatal(err)
		}
	}

	if english := read(""); english.Translation != nil {
		t.Fatalf("English read carries a translation: %+v", english.Translation)
	}
	if first := read("?lang=fr-FR"); first.Translation == nil || first.Translation.Status != "pending" || first.Translation.Language != "fr-FR" {
		t.Fatalf("first French read=%+v", first.Translation)
	}

	// A failed attempt stays unavailable during its cool-down.
	translate()
	if failed := read("?lang=fr-FR"); failed.Translation == nil || failed.Translation.Status != "unavailable" {
		t.Fatalf("after failure=%+v", failed.Translation)
	}
	var queued int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM river_job WHERE kind='personal_profile.translate' AND state IN ('available','scheduled','retryable')`).Scan(&queued); err != nil {
		t.Fatal(err)
	}
	if queued != 0 {
		t.Fatalf("translation requeued during cool-down: %d jobs", queued)
	}

	// After the cool-down the next read queues it again and it succeeds.
	if _, err = pool.Exec(ctx, `UPDATE personal_profile_translation_languages SET updated_at = now() - interval '11 minutes'`); err != nil {
		t.Fatal(err)
	}
	generator.mu.Lock()
	generator.fail, generator.batches = false, nil
	generator.mu.Unlock()
	if retry := read("?lang=fr-FR"); retry.Translation == nil || retry.Translation.Status != "pending" {
		t.Fatalf("after cool-down=%+v", retry.Translation)
	}
	translate()
	done := read("?lang=fr-FR")
	if done.Translation == nil || done.Translation.Status != "ready" || done.Translation.Profile == nil {
		t.Fatalf("after retry=%+v", done.Translation)
	}
	if got := done.Translation.Profile.Background.Overview; got != "[fr-FR] Avery coordinates design reviews." {
		t.Fatalf("translated overview=%q", got)
	}
	if done.Translation.Profile.Name != "Avery" {
		t.Fatalf("name was translated: %q", done.Translation.Profile.Name)
	}
	if got := done.Current.Profile.Background.Overview; strings.HasPrefix(got, "[") {
		t.Fatalf("English revision changed: %q", got)
	}
	generator.mu.Lock()
	batches := append([]int(nil), generator.batches...)
	generator.mu.Unlock()
	total := 0
	for _, size := range batches {
		if size > 20 {
			t.Fatalf("batch of %d fields exceeds 20: %v", size, batches)
		}
		total += size
	}
	if len(batches) < 2 || total <= 20 {
		t.Fatalf("expected several batches covering more than 20 fields, got %v", batches)
	}
}
