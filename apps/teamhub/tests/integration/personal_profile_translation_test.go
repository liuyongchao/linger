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
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/app"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/config"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/personalprofile"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/roomagent"
)

type translatingProfileGenerator struct {
	mu      sync.Mutex
	profile personalprofile.Document
	failAt  int
	batches []int
}

func (g *translatingProfileGenerator) Generate(context.Context, personalprofile.GenerationRequest) (personalprofile.GenerationResult, error) {
	return personalprofile.GenerationResult{Profile: g.profile}, nil
}

func (g *translatingProfileGenerator) Translate(_ context.Context, input personalprofile.TranslationRequest) (map[string]string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.batches = append(g.batches, len(input.Items))
	if len(g.batches) == g.failAt {
		return nil, errors.New("model invocation rate limited")
	}
	out := make(map[string]string, len(input.Items))
	for _, item := range input.Items {
		out[item.ID] = "[" + input.TargetLanguage + "] " + item.Text
	}
	return out, nil
}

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
	profile := testProfileDocument("Avery", facts[:12]...)
	for _, fact := range facts[12:] {
		profile.WorkingStyle.Points = append(profile.WorkingStyle.Points, personalprofile.Point{Title: "Source", Text: fact})
	}
	generator := &translatingProfileGenerator{profile: profile, failAt: 2}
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

	translate()
	if failed := read("?lang=fr-FR"); failed.Translation == nil || failed.Translation.Status != "unavailable" || failed.Translation.Profile != nil {
		t.Fatalf("after failure=%+v", failed.Translation)
	}
	var queued int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM river_job WHERE kind='personal_profile.translate' AND state IN ('available','scheduled','retryable')`).Scan(&queued); err != nil {
		t.Fatal(err)
	}
	if queued != 0 {
		t.Fatalf("translation requeued during cool-down: %d jobs", queued)
	}

	if _, err = pool.Exec(ctx, `UPDATE personal_profile_translation_languages SET updated_at = now() - interval '11 minutes'`); err != nil {
		t.Fatal(err)
	}
	if retry := read("?lang=fr-FR"); retry.Translation == nil || retry.Translation.Status != "pending" || retry.Translation.Profile != nil {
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
	if len(batches) != 3 || batches[0] != 20 || batches[1] > 20 || batches[2] != batches[1] {
		t.Fatalf("expected only the failed batch to repeat, got %v", batches)
	}
}

type profileTranslator func(context.Context, personalprofile.TranslationRequest) (map[string]string, error)

func (f profileTranslator) Translate(ctx context.Context, request personalprofile.TranslationRequest) (map[string]string, error) {
	return f(ctx, request)
}

type translationFixture struct {
	pool    *pgxpool.Pool
	service *personalprofile.Service
}

func newTranslationFixture(t *testing.T, translate profileTranslator) translationFixture {
	t.Helper()
	pool, err := pgxpool.New(t.Context(), newIntegrationDatabase(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return translationFixture{pool, personalprofile.New(pool, nil, nil, personalprofile.Options{
		TranslationEnabled: true, Translator: translate,
	})}
}

func (f translationFixture) publish(t *testing.T, base string, doc personalprofile.Document) string {
	t.Helper()
	r, err := f.service.WriteRevision(t.Context(), acmeTenant, "actor_acme_alice", "publish-"+base, base, doc, nil)
	if err != nil {
		t.Fatal(err)
	}
	return r.ID
}

func (f translationFixture) read(t *testing.T) *personalprofile.ProfileTranslation {
	t.Helper()
	p, err := f.service.GetProfileWithLanguage(t.Context(), "account_alice", acmeTenant, "fr-FR")
	if err != nil || p.Translation == nil {
		t.Fatalf("translation=%+v err=%v", p.Translation, err)
	}
	return p.Translation
}

func (f translationFixture) run(t *testing.T) {
	t.Helper()
	if err := runJobsOnce(t.Context(), f.pool, func(workers *river.Workers) {
		personalprofile.AddTranslationWorker(workers, f.service)
	}, "personal_profile.translate"); err != nil {
		t.Fatal(err)
	}
}

func TestPersonalProfileTranslationSkipsSupersededJobs(t *testing.T) {
	allowParallelIntegrationTest(t)
	var calls atomic.Int32
	fixture := newTranslationFixture(t, func(context.Context, personalprofile.TranslationRequest) (map[string]string, error) {
		calls.Add(1)
		return nil, errors.New("unexpected model request")
	})
	first := fixture.publish(t, "", testProfileDocument("Avery"))
	fixture.read(t)
	disabled := translationFixture{fixture.pool, personalprofile.New(fixture.pool, nil, nil)}
	second := disabled.publish(t, first, testProfileDocument("Avery", "New fact"))
	profile, err := disabled.service.GetProfileWithLanguage(t.Context(), "account_alice", acmeTenant, "fr-FR")
	if err != nil || profile.Current == nil || profile.Current.ID != second || profile.Translation != nil {
		t.Fatalf("disabled translation=%+v err=%v", profile.Translation, err)
	}
	fixture.run(t)
	if calls.Load() != 0 {
		t.Fatal("a superseded job sent the replacement profile to the model")
	}
}

func TestPersonalProfileTranslationDiscardsLateResults(t *testing.T) {
	allowParallelIntegrationTest(t)
	for _, test := range []struct {
		name string
		err  error
	}{
		{"success", nil},
		{"failure", errors.New("translation failed")},
	} {
		t.Run(test.name, func(t *testing.T) {
			const replacement = "Plans changed."
			var fixture translationFixture
			var first string
			var oldCalls atomic.Int32
			fixture = newTranslationFixture(t, func(ctx context.Context, req personalprofile.TranslationRequest) (map[string]string, error) {
				if req.Items[0].Text == replacement {
					return nil, roomagent.ErrModelCallPending
				}
				if oldCalls.Add(1) == 1 {
					revision := personalprofile.Document{Name: "Avery", Background: personalprofile.Background{Overview: replacement}}
					writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
					defer cancel()
					if _, err := fixture.service.WriteRevision(writeCtx, acmeTenant, "actor_acme_alice", "remove-facts", first, revision, nil); err != nil {
						t.Errorf("publish replacement: %v", err)
						return nil, err
					}
				}
				out := make(map[string]string, len(req.Items))
				for _, item := range req.Items {
					out[item.ID] = "Old " + item.Text
				}
				return out, test.err
			})
			facts := make([]string, 20)
			for i := range facts {
				facts[i] = fmt.Sprintf("Private fact %d.", i)
			}
			first = fixture.publish(t, "", testProfileDocument("Avery", facts...))
			fixture.read(t)
			fixture.run(t)
			var cached int
			var status, revision, current string
			err := fixture.pool.QueryRow(t.Context(), `SELECT
				(SELECT count(*) FROM personal_profile_field_translations), l.status, l.last_revision_id, c.revision_id
				FROM personal_profile_translation_languages l JOIN personal_profile_currents c USING (tenant_id,owner_actor_id)`).
				Scan(&cached, &status, &revision, &current)
			if err != nil {
				t.Fatal(err)
			}
			if oldCalls.Load() != 1 || cached != 0 || status != "pending" || revision != current || current == first {
				t.Fatalf("old calls=%d cached=%d status=%s revision=%s want pending for %s", oldCalls.Load(), cached, status, revision, current)
			}
		})
	}
}

func TestPersonalProfileTranslationValidatesEveryDestination(t *testing.T) {
	allowParallelIntegrationTest(t)
	const source = "Shared text"
	long := strings.Repeat("a", 201)
	fixture := newTranslationFixture(t, func(_ context.Context, req personalprofile.TranslationRequest) (map[string]string, error) {
		out := make(map[string]string, len(req.Items))
		for _, item := range req.Items {
			out[item.ID] = long
		}
		return out, nil
	})
	doc := personalprofile.Document{Name: "Avery", Background: personalprofile.Background{Overview: source}}
	first := fixture.publish(t, "", doc)
	fixture.read(t)
	fixture.run(t)
	if tr := fixture.read(t); tr.Profile == nil || tr.Profile.Background.Overview != long {
		t.Fatalf("valid paragraph translation=%+v", tr)
	}
	doc.Background.Points = []personalprofile.Point{{Title: source, Text: "More detail."}}
	fixture.publish(t, first, doc)
	if tr := fixture.read(t); tr.Status != "pending" || tr.Profile != nil {
		t.Fatalf("invalid partial translation=%+v", tr)
	}
	fixture.run(t)
	if tr := fixture.read(t); tr.Status != "unavailable" || tr.Profile != nil {
		t.Fatalf("invalid completed translation=%+v", tr)
	}
}

func TestPersonalProfileTranslationStopsWaitingForOfflineComputer(t *testing.T) {
	allowParallelIntegrationTest(t)
	fixture := newTranslationFixture(t, func(context.Context, personalprofile.TranslationRequest) (map[string]string, error) {
		return nil, roomagent.ErrModelCallComputerOffline
	})
	fixture.publish(t, "", testProfileDocument("Avery"))
	fixture.read(t)
	if _, err := fixture.pool.Exec(t.Context(), `UPDATE river_job SET created_at=now()-interval '8 days' WHERE kind='personal_profile.translate'`); err != nil {
		t.Fatal(err)
	}
	fixture.run(t)
	if tr := fixture.read(t); tr.Status != "unavailable" {
		t.Fatalf("expired wait=%+v", tr)
	}
}
