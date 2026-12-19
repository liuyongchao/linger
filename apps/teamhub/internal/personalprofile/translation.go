package personalprofile

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/roomagent"
)

// TranslationStatus reports the availability of a display translation for the
// current Profile Revision.
type TranslationStatus string

const (
	// TranslationStatusReady means every translatable field of the current
	// revision has a cached translation.
	TranslationStatusReady TranslationStatus = "ready"
	// TranslationStatusPending means background translation is queued or running.
	TranslationStatusPending TranslationStatus = "pending"
	// TranslationStatusUnavailable means translation failed or is unavailable;
	// the UI falls back to the English original.
	TranslationStatusUnavailable TranslationStatus = "unavailable"
)

// ProfileTranslation is the optional display translation attached to Profile
// responses when a non-English language is requested and enabled.
type ProfileTranslation struct {
	Language   string
	Status     TranslationStatus
	RevisionID string
	Profile    *Document
}

// TranslationItem is one unique plain-text field sent for batch translation.
type TranslationItem struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

// TranslationRequest carries a batch of Profile fields to translate into one
// target display language.
type TranslationRequest struct {
	TenantID       string
	OwnerActorID   string
	TargetLanguage string
	Glossary       []string
	Items          []TranslationItem
}

// Translator translates batches of Personal Profile plain-text fields.
type Translator interface {
	Translate(ctx context.Context, input TranslationRequest) (map[string]string, error)
}

const (
	maxGlossaryTerms     = 100
	maxGlossaryTermRunes = 120
	maxTranslatedRunes   = 4000
)

var (
	translationLanguagePattern = regexp.MustCompile(`^[A-Za-z0-9-]+$`)
	urlOnlyPattern             = regexp.MustCompile(`(?i)^https?://\S+$`)
	emailOnlyPattern           = regexp.MustCompile(`^[^\s@]+@[^\s@]+\.[^\s@]+$`)
)

// NormalizeTranslationLanguage validates and normalizes a BCP 47 display
// language tag. It returns ("", false) for empty, invalid, or English tags
// because English is the canonical stored language and requires no translation.
func NormalizeTranslationLanguage(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) < 2 || len(trimmed) > 32 || !translationLanguagePattern.MatchString(trimmed) {
		return "", false
	}
	parts := strings.Split(trimmed, "-")
	if len(parts) == 0 || parts[0] == "" {
		return "", false
	}
	primary := strings.ToLower(parts[0])
	if primary == "en" {
		return "", false
	}
	normalized := make([]string, len(parts))
	normalized[0] = primary
	for i := 1; i < len(parts); i++ {
		part := parts[i]
		if part == "" {
			return "", false
		}
		switch len(part) {
		case 2:
			normalized[i] = strings.ToUpper(part)
		case 4:
			normalized[i] = strings.ToUpper(part[:1]) + strings.ToLower(part[1:])
		default:
			normalized[i] = strings.ToLower(part)
		}
	}
	return strings.Join(normalized, "-"), true
}

// fieldTextSHA256 hashes one trimmed plain-text field for cache lookup.
func fieldTextSHA256(text string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(text)))
	return hex.EncodeToString(sum[:])
}

// shouldSkipTranslation skips empty strings, URLs, emails, and strings without
// any Unicode letters (such as pure dates or numbers).
func shouldSkipTranslation(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return true
	}
	if urlOnlyPattern.MatchString(trimmed) || emailOnlyPattern.MatchString(trimmed) {
		return true
	}
	for _, r := range trimmed {
		if unicode.IsLetter(r) {
			return false
		}
	}
	return true
}

type translatableField struct {
	SHA256 string
	Text   string
}

// extractTranslatableFields returns unique translatable plain-text fields from
// doc in deterministic order. Timeline periods, timeline kinds, and the
// document name are intentionally excluded.
func extractTranslatableFields(doc Document) []translatableField {
	seen := make(map[string]struct{})
	var fields []translatableField
	add := func(value string) {
		trimmed := strings.TrimSpace(value)
		if shouldSkipTranslation(trimmed) {
			return
		}
		hash := fieldTextSHA256(trimmed)
		if _, exists := seen[hash]; exists {
			return
		}
		seen[hash] = struct{}{}
		fields = append(fields, translatableField{SHA256: hash, Text: trimmed})
	}
	addPoints := func(points []Point) {
		for _, point := range points {
			add(point.Title)
			add(point.Text)
			for _, item := range point.Items {
				add(item)
			}
		}
	}
	addModule := func(module Module) {
		add(module.Overview)
		addPoints(module.Points)
	}

	add(doc.Background.Overview)
	addPoints(doc.Background.Points)
	for _, entry := range doc.Background.Timeline {
		add(entry.Organization)
		add(entry.Place)
		add(entry.Role)
		add(entry.Description)
		for _, detail := range entry.Details {
			add(detail)
		}
	}
	addModule(doc.CommunicationStyle)
	addModule(doc.WorkingStyle)
	addModule(doc.Preferences)
	addModule(doc.WritingStyle)
	return fields
}

// applyFieldTranslations returns a copy of doc with cached translations
// substituted by source SHA-256, along with counts of translated and total
// translatable field occurrences.
func applyFieldTranslations(doc Document, cached map[string]string) (Document, int, int) {
	translatedCount := 0
	totalCount := 0
	translate := func(value string) string {
		trimmed := strings.TrimSpace(value)
		if shouldSkipTranslation(trimmed) {
			return value
		}
		totalCount++
		if out, ok := cached[fieldTextSHA256(trimmed)]; ok && strings.TrimSpace(out) != "" {
			translatedCount++
			return out
		}
		return value
	}
	translatePoints := func(points []Point) []Point {
		out := make([]Point, len(points))
		for i, point := range points {
			items := make([]string, len(point.Items))
			for j, item := range point.Items {
				items[j] = translate(item)
			}
			out[i] = Point{
				Title: translate(point.Title),
				Text:  translate(point.Text),
				Items: items,
			}
		}
		return out
	}
	translateModule := func(module Module) Module {
		return Module{
			Overview: translate(module.Overview),
			Points:   translatePoints(module.Points),
		}
	}

	timeline := make([]TimelineEntry, len(doc.Background.Timeline))
	for i, entry := range doc.Background.Timeline {
		details := make([]string, len(entry.Details))
		for j, detail := range entry.Details {
			details[j] = translate(detail)
		}
		timeline[i] = TimelineEntry{
			Kind:         entry.Kind,
			Period:       entry.Period,
			Organization: translate(entry.Organization),
			Place:        translate(entry.Place),
			Role:         translate(entry.Role),
			Description:  translate(entry.Description),
			Details:      details,
		}
	}
	out := Document{
		Name: doc.Name,
		Background: Background{
			Overview: translate(doc.Background.Overview),
			Points:   translatePoints(doc.Background.Points),
			Timeline: timeline,
		},
		CommunicationStyle: translateModule(doc.CommunicationStyle),
		WorkingStyle:       translateModule(doc.WorkingStyle),
		Preferences:        translateModule(doc.Preferences),
		WritingStyle:       translateModule(doc.WritingStyle),
	}
	return out, translatedCount, totalCount
}

// sanitizeTranslatedField validates one model-translated plain-text field so it
// cannot inject Markdown headings, scripts, or images into the rendered view.
func sanitizeTranslatedField(value string) (string, bool) {
	cleaned := strings.TrimSpace(sanitizeProfileText(value))
	if cleaned == "" || !utf8.ValidString(cleaned) || utf8.RuneCountInString(cleaned) > maxTranslatedRunes {
		return "", false
	}
	lower := strings.ToLower(cleaned)
	if strings.Contains(lower, "<script") || strings.Contains(cleaned, "![") {
		return "", false
	}
	for _, line := range strings.Split(cleaned, "\n") {
		if strings.HasPrefix(strings.TrimLeft(line, " \t"), "#") {
			return "", false
		}
	}
	return cleaned, true
}

// Translate translates a batch of Profile plain-text fields through the same
// Agent Service model channel used for Personal Profile generation.
func (g *HTTPGenerator) Translate(ctx context.Context, input TranslationRequest) (map[string]string, error) {
	if len(input.Items) == 0 {
		return map[string]string{}, nil
	}
	payload := struct {
		TargetLanguage string            `json:"target_language"`
		Glossary       []string          `json:"glossary,omitempty"`
		Items          []TranslationItem `json:"items"`
	}{
		TargetLanguage: input.TargetLanguage,
		Glossary:       input.Glossary,
		Items:          input.Items,
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	schema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"items"},
		"properties": map[string]any{
			"items": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"required":             []string{"id", "text"},
					"properties": map[string]any{
						"id":   map[string]any{"type": "string"},
						"text": map[string]any{"type": "string"},
					},
				},
			},
		},
	}
	output, _, err := g.models.Structured(ctx, roomagent.ModelCallRequest{
		Kind:         roomagent.KindProfile,
		Key:          "profile-translate:" + input.TenantID + ":" + input.OwnerActorID + ":" + input.TargetLanguage,
		Owner:        roomagent.ModelCallOwner{TenantID: input.TenantID, OwnerActorID: input.OwnerActorID},
		Instructions: promptFile("translate-profile.md"),
		Input:        string(encoded),
		Timeout:      g.timeout,
	}, "personal_profile_translation", schema)
	if err != nil {
		return nil, errors.Join(ErrGeneratorUnavailable, err)
	}
	return decodeTranslationOutput(output, input.Items)
}

func decodeTranslationOutput(output []byte, requested []TranslationItem) (map[string]string, error) {
	var raw struct {
		Items []TranslationItem `json:"items"`
	}
	if err := json.Unmarshal(output, &raw); err != nil {
		return nil, fmt.Errorf("invalid translation json: %w", err)
	}
	expected := make(map[string]struct{}, len(requested))
	for _, item := range requested {
		expected[item.ID] = struct{}{}
	}
	translated := make(map[string]string, len(requested))
	for _, item := range raw.Items {
		if _, ok := expected[item.ID]; !ok {
			continue
		}
		if _, dup := translated[item.ID]; dup {
			return nil, fmt.Errorf("duplicate translated item %s", item.ID)
		}
		cleaned, valid := sanitizeTranslatedField(item.Text)
		if !valid {
			return nil, fmt.Errorf("invalid translated text for item %s", item.ID)
		}
		translated[item.ID] = cleaned
	}
	if len(translated) != len(expected) {
		return nil, fmt.Errorf("incomplete translation output: got %d of %d items", len(translated), len(expected))
	}
	return translated, nil
}

// buildTranslationItems assigns stable sequential IDs to missing fields.
func buildTranslationItems(fields []translatableField) ([]TranslationItem, map[string]string) {
	items := make([]TranslationItem, 0, len(fields))
	idToHash := make(map[string]string, len(fields))
	for i, field := range fields {
		id := "f" + strconv.Itoa(i+1)
		items = append(items, TranslationItem{ID: id, Text: field.Text})
		idToHash[id] = field.SHA256
	}
	return items, idToHash
}

// loadWikiGlossary reads bounded canonical entity titles (people, companies,
// projects) from the Human's Personal Wiki so proper nouns translate back to
// their original names consistently.
func loadWikiGlossary(ctx context.Context, db interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, tenantID, actorID string) []string {
	rows, err := db.Query(ctx, `
		SELECT d.title
		FROM personal_wikis pw
		JOIN document_wiki_pages p ON p.wiki_id = pw.id AND p.tenant_id = pw.tenant_id
		JOIN documents d ON d.id = p.document_id AND d.tenant_id = p.tenant_id
		WHERE pw.tenant_id = $1
		  AND pw.owner_actor_id = $2
		  AND pw.deleted_at IS NULL
		  AND d.status = 'active'
		  AND (p.page_key LIKE 'people/%' OR p.page_key LIKE 'companies/%' OR p.page_key LIKE 'projects/%')
		ORDER BY d.updated_at DESC
		LIMIT $3`, tenantID, actorID, maxGlossaryTerms)
	if err != nil {
		return nil
	}
	defer rows.Close()
	seen := make(map[string]struct{})
	var terms []string
	for rows.Next() {
		var title string
		if scanErr := rows.Scan(&title); scanErr != nil {
			continue
		}
		title = strings.TrimSpace(title)
		if title == "" || utf8.RuneCountInString(title) > maxGlossaryTermRunes {
			continue
		}
		if _, exists := seen[title]; exists {
			continue
		}
		seen[title] = struct{}{}
		terms = append(terms, title)
	}
	return terms
}

// pruneFieldTranslationsTx removes cached field translations whose source text
// is no longer present in the new current Revision, ensuring deleted or
// forgotten facts never remain in the translation cache.
func pruneFieldTranslationsTx(ctx context.Context, tx pgx.Tx, tenantID, actorID string, doc Document) error {
	fields := extractTranslatableFields(doc)
	if len(fields) == 0 {
		_, err := tx.Exec(ctx, `DELETE FROM personal_profile_field_translations WHERE tenant_id=$1 AND owner_actor_id=$2`, tenantID, actorID)
		return err
	}
	hashes := make([]string, len(fields))
	for i, field := range fields {
		hashes[i] = field.SHA256
	}
	_, err := tx.Exec(ctx, `DELETE FROM personal_profile_field_translations WHERE tenant_id=$1 AND owner_actor_id=$2 AND NOT (source_sha256 = ANY($3))`, tenantID, actorID, hashes)
	return err
}
