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
)

const (
	translationKind        = "personal_profile.translate"
	translationMaxAttempts = 2
	translationTimeout     = 15 * time.Minute
	// translationBatchSize bounds the fields sent in one model call.
	translationBatchSize = 20
	// translationRetryCooldown is how long a failed translation of the same
	// Revision stays unavailable before a read queues it again.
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

func (TranslationArgs) Kind() string { return translationKind }

func (TranslationArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:       jobs.QueueGeneration,
		MaxAttempts: translationMaxAttempts,
		Priority:    4,
		UniqueOpts:  jobs.UniqueUnfinished,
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
	return w.service.runTranslation(ctx, job.Args)
}

func enqueueProfileTranslationTx(ctx context.Context, tx pgx.Tx, tenantID, actorID, language, revisionID string) error {
	return jobs.InsertTx(ctx, tx, TranslationArgs{
		TenantID:     tenantID,
		OwnerActorID: actorID,
		Language:     language,
		RevisionID:   revisionID,
	}, nil)
}

// enqueueSavedProfileTranslationsTx queues background translation for every
// display language the Human has previously viewed once a new Revision lands.
func (s *Service) enqueueSavedProfileTranslationsTx(ctx context.Context, tx pgx.Tx, tenantID, actorID, revisionID string) error {
	if !s.translationEnabled {
		return nil
	}
	rows, err := tx.Query(ctx, `SELECT language FROM personal_profile_translation_languages WHERE tenant_id=$1 AND owner_actor_id=$2`, tenantID, actorID)
	if err != nil {
		return err
	}
	var languages []string
	for rows.Next() {
		var lang string
		if scanErr := rows.Scan(&lang); scanErr != nil {
			rows.Close()
			return scanErr
		}
		languages = append(languages, lang)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, lang := range languages {
		if _, err := tx.Exec(ctx, `UPDATE personal_profile_translation_languages SET status='pending',last_error_code='',updated_at=now() WHERE tenant_id=$1 AND owner_actor_id=$2 AND language=$3`, tenantID, actorID, lang); err != nil {
			return err
		}
		if err := enqueueProfileTranslationTx(ctx, tx, tenantID, actorID, lang, revisionID); err != nil {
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
	fields := extractTranslatableFields(current.Profile)
	hashes := make([]string, len(fields))
	for i, field := range fields {
		hashes[i] = field.SHA256
	}
	cached, err := s.loadCachedFieldTranslations(ctx, current.TenantID, current.OwnerActorID, language, hashes)
	if err != nil {
		return ProfileTranslation{}, err
	}
	translatedDoc, translatedCount, totalCount := applyFieldTranslations(current.Profile, cached)
	if translatedCount == totalCount {
		if err := s.upsertTranslationLanguageState(ctx, current.TenantID, current.OwnerActorID, language, TranslationStatusReady, current.ID, ""); err != nil {
			return ProfileTranslation{}, err
		}
		return ProfileTranslation{
			Language:   language,
			Status:     TranslationStatusReady,
			RevisionID: current.ID,
			Profile:    &translatedDoc,
		}, nil
	}

	var partial *Document
	if translatedCount > 0 {
		partial = &translatedDoc
	}
	if s.translator == nil {
		return ProfileTranslation{
			Language:   language,
			Status:     TranslationStatusUnavailable,
			RevisionID: current.ID,
			Profile:    partial,
		}, nil
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return ProfileTranslation{}, err
	}
	defer tx.Rollback(ctx)
	var existingStatus, lastRevisionID string
	var coolingDown bool
	err = tx.QueryRow(ctx, `
		SELECT status, last_revision_id, updated_at > now() - make_interval(secs => $4)
		FROM personal_profile_translation_languages
		WHERE tenant_id=$1 AND owner_actor_id=$2 AND language=$3 FOR UPDATE`,
		current.TenantID, current.OwnerActorID, language, translationRetryCooldown.Seconds()).Scan(&existingStatus, &lastRevisionID, &coolingDown)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return ProfileTranslation{}, err
	}
	// A failed translation is usually transient (rate limits, an offline
	// Computer), so it only stays unavailable for a cool-down before a later
	// read queues it again. The cool-down keeps page polling from retrying
	// into the same limit.
	if existingStatus == string(TranslationStatusUnavailable) && lastRevisionID == current.ID && coolingDown {
		return ProfileTranslation{
			Language:   language,
			Status:     TranslationStatusUnavailable,
			RevisionID: current.ID,
			Profile:    partial,
		}, nil
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO personal_profile_translation_languages(tenant_id,owner_actor_id,language,status,last_revision_id,last_error_code,updated_at)
		VALUES($1,$2,$3,'pending',$4,'',now())
		ON CONFLICT (tenant_id, owner_actor_id, language) DO UPDATE
		SET status='pending',last_revision_id=excluded.last_revision_id,last_error_code='',updated_at=now()`,
		current.TenantID, current.OwnerActorID, language, current.ID); err != nil {
		return ProfileTranslation{}, err
	}
	if err := enqueueProfileTranslationTx(ctx, tx, current.TenantID, current.OwnerActorID, language, current.ID); err != nil {
		return ProfileTranslation{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ProfileTranslation{}, err
	}
	return ProfileTranslation{
		Language:   language,
		Status:     TranslationStatusPending,
		RevisionID: current.ID,
		Profile:    partial,
	}, nil
}

func (s *Service) runTranslation(ctx context.Context, args TranslationArgs) error {
	if !s.translationEnabled {
		return nil
	}
	language, ok := NormalizeTranslationLanguage(args.Language)
	if !ok {
		return nil
	}
	currentID, err := s.currentRevisionID(ctx, args.TenantID, args.OwnerActorID)
	if err != nil || currentID == "" {
		return err
	}
	current, err := loadRevision(ctx, s.pool, args.TenantID, args.OwnerActorID, currentID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	fields := extractTranslatableFields(current.Profile)
	hashes := make([]string, len(fields))
	for i, field := range fields {
		hashes[i] = field.SHA256
	}
	cached, err := s.loadCachedFieldTranslations(ctx, args.TenantID, args.OwnerActorID, language, hashes)
	if err != nil {
		return err
	}
	var missing []translatableField
	for _, field := range fields {
		if _, found := cached[field.SHA256]; !found {
			missing = append(missing, field)
		}
	}
	if len(missing) == 0 {
		return s.upsertTranslationLanguageState(ctx, args.TenantID, args.OwnerActorID, language, TranslationStatusReady, current.ID, "")
	}
	if s.translator == nil {
		return s.upsertTranslationLanguageState(ctx, args.TenantID, args.OwnerActorID, language, TranslationStatusUnavailable, current.ID, "TRANSLATOR_UNAVAILABLE")
	}

	glossary := loadWikiGlossary(ctx, s.pool, args.TenantID, args.OwnerActorID)
	started := time.Now()
	translatedFields := 0
	// Translate in batches and save each batch as it lands. A large Profile in
	// one model call can outlast the job, and a later failure must not throw
	// away the fields already translated; the next attempt only sends what is
	// still missing.
	for start := 0; start < len(missing); start += translationBatchSize {
		batch := missing[start:min(start+translationBatchSize, len(missing))]
		items, idToHash := buildTranslationItems(batch)
		translated, translateErr := s.translator.Translate(ctx, TranslationRequest{
			TenantID:       args.TenantID,
			OwnerActorID:   args.OwnerActorID,
			TargetLanguage: language,
			Glossary:       glossary,
			Items:          items,
		})
		if errors.Is(translateErr, roomagent.ErrModelCallComputerOffline) || errors.Is(translateErr, roomagent.ErrModelCallPending) {
			return river.JobSnooze(jobs.ComputerOfflineRetryDelay)
		}
		if translateErr != nil {
			slog.Default().Warn("personal_profile.translation_failed",
				"tenant_id", args.TenantID, "owner_actor_id", args.OwnerActorID,
				"language", language, "revision_id", current.ID,
				"missing_fields", len(missing)-translatedFields, "translated_fields", translatedFields,
				"error", translateErr)
			// The job context may already be past its deadline; record the
			// failure on a fresh one so the language does not stay pending.
			stateCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			return s.upsertTranslationLanguageState(stateCtx, args.TenantID, args.OwnerActorID, language, TranslationStatusUnavailable, current.ID, "TRANSLATION_FAILED")
		}
		if err := s.saveFieldTranslations(ctx, args.TenantID, args.OwnerActorID, language, translated, idToHash); err != nil {
			return err
		}
		translatedFields += len(batch)
	}
	if err := s.upsertTranslationLanguageState(ctx, args.TenantID, args.OwnerActorID, language, TranslationStatusReady, current.ID, ""); err != nil {
		return err
	}
	slog.Default().Info("personal_profile.translation_completed",
		"tenant_id", args.TenantID, "owner_actor_id", args.OwnerActorID,
		"language", language, "revision_id", current.ID,
		"translated_fields", len(missing), "cached_fields", len(fields)-len(missing),
		"glossary_terms", len(glossary), "duration_ms", time.Since(started).Milliseconds())
	return nil
}

// saveFieldTranslations caches one batch of translated fields by source hash.
func (s *Service) saveFieldTranslations(ctx context.Context, tenantID, actorID, language string, translated, idToHash map[string]string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	for id, text := range translated {
		hash, ok := idToHash[id]
		if !ok {
			continue
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO personal_profile_field_translations(tenant_id,owner_actor_id,language,source_sha256,translated_text,updated_at)
			VALUES($1,$2,$3,$4,$5,now())
			ON CONFLICT (tenant_id, owner_actor_id, language, source_sha256) DO UPDATE
			SET translated_text=excluded.translated_text,updated_at=now()`,
			tenantID, actorID, language, hash, text); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (s *Service) loadCachedFieldTranslations(ctx context.Context, tenantID, actorID, language string, hashes []string) (map[string]string, error) {
	result := make(map[string]string, len(hashes))
	if len(hashes) == 0 {
		return result, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT source_sha256, translated_text
		FROM personal_profile_field_translations
		WHERE tenant_id=$1 AND owner_actor_id=$2 AND language=$3 AND source_sha256 = ANY($4)`,
		tenantID, actorID, language, hashes)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var hash, text string
		if err := rows.Scan(&hash, &text); err != nil {
			return nil, err
		}
		result[hash] = text
	}
	return result, rows.Err()
}

func (s *Service) upsertTranslationLanguageState(ctx context.Context, tenantID, actorID, language string, status TranslationStatus, revisionID, errorCode string) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO personal_profile_translation_languages(tenant_id,owner_actor_id,language,status,last_revision_id,last_error_code,updated_at)
		VALUES($1,$2,$3,$4,$5,$6,now())
		ON CONFLICT (tenant_id, owner_actor_id, language) DO UPDATE
		SET status=excluded.status,last_revision_id=excluded.last_revision_id,last_error_code=excluded.last_error_code,updated_at=now()`,
		tenantID, actorID, language, string(status), revisionID, errorCode)
	return err
}
