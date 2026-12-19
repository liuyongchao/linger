package personalprofile

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/jobs"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/roomagent"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/store"
)

const (
	translationKind          = "personal_profile.translate"
	translationMaxAttempts   = 2
	translationTimeout       = 15 * time.Minute
	translationBatchSize     = 20
	translationRetryCooldown = 10 * time.Minute
)

// TranslationArgs asks the background worker to translate any uncached fields
// of one Human's current Profile Revision into Language.
type TranslationArgs struct {
	TenantID     string `json:"tenant_id"`
	OwnerActorID string `json:"owner_actor_id"`
	Language     string `json:"language"`
	RevisionID   string `json:"revision_id"`
}

// Kind identifies the job for the TeamHub generation queue.
func (TranslationArgs) Kind() string { return translationKind }

// InsertOpts coalesces concurrent requests for one revision and language.
func (TranslationArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:       jobs.QueueGeneration,
		MaxAttempts: translationMaxAttempts,
		Priority:    4,
		UniqueOpts:  jobs.UniqueUnfinishedOrRetrying,
	}
}

// AddTranslationWorker registers the Personal Profile display translation
// worker on workers.
func AddTranslationWorker(workers *river.Workers, service *Service) {
	river.AddWorker(workers, &translationWorker{service: service})
}

type translationWorker struct {
	river.WorkerDefaults[TranslationArgs]
	service *Service
}

func (w *translationWorker) Timeout(*river.Job[TranslationArgs]) time.Duration {
	return translationTimeout
}

func (w *translationWorker) Work(ctx context.Context, job *river.Job[TranslationArgs]) error {
	return w.service.runTranslation(ctx, job.Args, job.CreatedAt)
}

func (s *Service) enqueueSavedProfileTranslationsTx(ctx context.Context, tx pgx.Tx, tenantID, actorID, revisionID string) error {
	if !s.translationEnabled {
		return nil
	}
	languages, err := store.New(tx).QueueSavedProfileTranslationLanguages(ctx, store.QueueSavedProfileTranslationLanguagesParams{
		TenantID: tenantID, OwnerActorID: actorID, LastRevisionID: revisionID,
	})
	if err != nil {
		return err
	}
	for _, lang := range languages {
		args := TranslationArgs{TenantID: tenantID, OwnerActorID: actorID, Language: lang, RevisionID: revisionID}
		if err := jobs.InsertTx(ctx, tx, args, nil); err != nil {
			return err
		}
	}
	return nil
}

// GetProfileWithLanguage returns the Human's Profile and, when server-side
// translation is enabled and rawLanguage is a supported non-English tag,
// attaches the current Revision's display translation state.
func (s *Service) GetProfileWithLanguage(ctx context.Context, accountID, tenantID, rawLanguage string) (Profile, error) {
	profile, err := s.GetProfile(ctx, accountID, tenantID)
	if err != nil || !s.translationEnabled || profile.Current == nil {
		return profile, err
	}
	language, ok := NormalizeTranslationLanguage(rawLanguage)
	if !ok {
		return profile, nil
	}
	translation, err := s.resolveProfileTranslation(ctx, profile.Current, language)
	if err != nil {
		slog.Default().Warn("personal_profile.translation_lookup_failed",
			"tenant_id", tenantID, "owner_actor_id", profile.Current.OwnerActorID, "language", language, "error", err)
		fallback := ProfileTranslation{
			Language:   language,
			Status:     TranslationStatusUnavailable,
			RevisionID: profile.Current.ID,
		}
		profile.Translation = &fallback
		return profile, nil
	}
	profile.Translation = &translation
	return profile, nil
}

func (s *Service) resolveProfileTranslation(ctx context.Context, current *Revision, language string) (ProfileTranslation, error) {
	args := TranslationArgs{
		TenantID: current.TenantID, OwnerActorID: current.OwnerActorID, Language: language, RevisionID: current.ID,
	}
	result := ProfileTranslation{Language: language, RevisionID: current.ID, Status: TranslationStatusUnavailable}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return result, err
	}
	defer tx.Rollback(ctx)
	currentID, err := lockCurrentRevision(ctx, tx, args.TenantID, args.OwnerActorID)
	if err != nil || currentID != args.RevisionID {
		return result, err
	}
	queries := store.New(tx)
	content, err := loadTranslationContent(ctx, queries, args, current.Profile)
	if err != nil {
		return result, err
	}
	switch {
	case len(content.missing) == 0:
		result.Status = TranslationStatusReady
		result.Profile = content.profile
	case s.translator == nil:
		return result, nil
	default:
		state, err := queries.GetProfileTranslationState(ctx, store.GetProfileTranslationStateParams{
			TenantID: args.TenantID, OwnerActorID: args.OwnerActorID, Language: language,
			CooldownSeconds: translationRetryCooldown.Seconds(),
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return result, err
		}
		if state.Status == string(TranslationStatusUnavailable) && state.LastRevisionID == current.ID && state.CoolingDown {
			return result, nil
		}
		result.Status = TranslationStatusPending
		if err := jobs.InsertTx(ctx, tx, args, nil); err != nil {
			return result, err
		}
	}
	if err := saveTranslationState(ctx, queries, args, result.Status, ""); err != nil {
		return result, err
	}
	return result, tx.Commit(ctx)
}

type translationContent struct {
	cached  map[string]string
	missing []translatableField
	profile *Document
}

func loadTranslationContent(ctx context.Context, queries *store.Queries, args TranslationArgs, doc Document) (translationContent, error) {
	fields := extractTranslatableFields(doc)
	if len(fields) == 0 {
		return translationContent{profile: &doc}, nil
	}
	rows, err := queries.ListProfileFieldTranslations(ctx, store.ListProfileFieldTranslationsParams{
		TenantID: args.TenantID, OwnerActorID: args.OwnerActorID, Language: args.Language, SourceHashes: fieldHashes(fields),
	})
	if err != nil {
		return translationContent{}, err
	}
	content := translationContent{cached: make(map[string]string, len(fields))}
	for _, row := range rows {
		content.cached[row.SourceSha256] = row.TranslatedText
	}
	if len(content.cached) > 0 {
		translated, err := translatedProfile(doc, content.cached)
		if err != nil {
			clear(content.cached)
		} else {
			content.profile = &translated
		}
	}
	for _, field := range fields {
		if _, found := content.cached[field.SHA256]; !found {
			content.missing = append(content.missing, field)
		}
	}
	return content, nil
}

func (s *Service) runTranslation(ctx context.Context, args TranslationArgs, createdAt time.Time) error {
	if !s.translationEnabled {
		return nil
	}
	language, ok := NormalizeTranslationLanguage(args.Language)
	if !ok {
		return nil
	}
	args.Language = language
	currentID, err := s.currentRevisionID(ctx, args.TenantID, args.OwnerActorID)
	if err != nil || currentID == "" || currentID != args.RevisionID {
		return err
	}
	current, err := loadRevision(ctx, s.pool, args.TenantID, args.OwnerActorID, currentID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	queries := store.New(s.pool)
	content, err := loadTranslationContent(ctx, queries, args, current.Profile)
	if err != nil {
		return err
	}
	if len(content.missing) == 0 {
		_, err = s.saveTranslationIfCurrent(ctx, args, nil, TranslationStatusReady, "")
		return err
	}
	if s.translator == nil {
		_, err = s.saveTranslationIfCurrent(ctx, args, nil, TranslationStatusUnavailable, "TRANSLATOR_UNAVAILABLE")
		return err
	}

	glossary := loadWikiGlossary(ctx, queries, args)
	started := time.Now()
	cachedCount := len(content.cached)
	for start := 0; start < len(content.missing); start += translationBatchSize {
		end := min(start+translationBatchSize, len(content.missing))
		items, idToHash := buildTranslationItems(content.missing[start:end])
		translated, translateErr := s.translator.Translate(ctx, TranslationRequest{
			TenantID:       args.TenantID,
			OwnerActorID:   args.OwnerActorID,
			TargetLanguage: language,
			Glossary:       glossary,
			Items:          items,
		})
		waiting := errors.Is(translateErr, roomagent.ErrModelCallComputerOffline) || errors.Is(translateErr, roomagent.ErrModelCallPending)
		if waiting && !jobs.ComputerOfflineWaitExpired(createdAt, time.Now()) {
			currentID, err = s.currentRevisionID(ctx, args.TenantID, args.OwnerActorID)
			if err != nil || currentID != args.RevisionID {
				return err
			}
			return river.JobSnooze(jobs.ComputerOfflineRetryDelay)
		}
		var batch map[string]string
		if translateErr == nil {
			batch, translateErr = content.validateBatch(current.Profile, translated, idToHash)
		}
		if translateErr != nil {
			slog.Default().Warn("personal_profile.translation_failed",
				"tenant_id", args.TenantID, "owner_actor_id", args.OwnerActorID,
				"language", language, "revision_id", current.ID,
				"missing_fields", len(content.missing)-start, "translated_fields", start,
				"error", translateErr)
			stateCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			_, err = s.saveTranslationIfCurrent(stateCtx, args, nil, TranslationStatusUnavailable, "TRANSLATION_FAILED")
			return err
		}
		status := TranslationStatusPending
		if end == len(content.missing) {
			status = TranslationStatusReady
		}
		saved, err := s.saveTranslationIfCurrent(ctx, args, batch, status, "")
		if err != nil || !saved {
			return err
		}
	}
	slog.Default().Info("personal_profile.translation_completed",
		"tenant_id", args.TenantID, "owner_actor_id", args.OwnerActorID,
		"language", language, "revision_id", current.ID,
		"translated_fields", len(content.missing), "cached_fields", cachedCount,
		"glossary_terms", len(glossary), "duration_ms", time.Since(started).Milliseconds())
	return nil
}

func (s *Service) saveTranslationIfCurrent(ctx context.Context, args TranslationArgs, batch map[string]string, status TranslationStatus, code string) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	currentID, err := lockCurrentRevision(ctx, tx, args.TenantID, args.OwnerActorID)
	if err != nil || currentID != args.RevisionID {
		return false, err
	}
	queries := store.New(tx)
	for hash, text := range batch {
		if err := queries.SaveProfileFieldTranslation(ctx, store.SaveProfileFieldTranslationParams{
			TenantID: args.TenantID, OwnerActorID: args.OwnerActorID, Language: args.Language,
			SourceSha256: hash, TranslatedText: text,
		}); err != nil {
			return false, err
		}
	}
	if err := saveTranslationState(ctx, queries, args, status, code); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}

func saveTranslationState(ctx context.Context, queries *store.Queries, args TranslationArgs, status TranslationStatus, code string) error {
	return queries.UpsertProfileTranslationState(ctx, store.UpsertProfileTranslationStateParams{
		TenantID: args.TenantID, OwnerActorID: args.OwnerActorID, Language: args.Language,
		LastRevisionID: args.RevisionID, Status: string(status), LastErrorCode: code,
	})
}
