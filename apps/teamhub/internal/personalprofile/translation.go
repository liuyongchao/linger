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
	"github.com/simplexai-labs/linger/apps/teamhub/internal/store"
	"golang.org/x/text/language"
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

// NormalizeTranslationLanguage returns a canonical non-English display tag.
// Arbitrary extensions and private names would each schedule recurring work.
func NormalizeTranslationLanguage(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) < 2 || len(trimmed) > 32 || !translationLanguagePattern.MatchString(trimmed) {
		return "", false
	}
	tag, err := language.Parse(trimmed)
	if err != nil || len(tag.Extensions()) != 0 || len(tag.String()) > 32 {
		return "", false
	}
	base, script, region := tag.Raw()
	if base.IsPrivateUse() || script.IsPrivateUse() || region.IsPrivateUse() {
		return "", false
	}
	switch base.String() {
	case "en", "und", "mul", "zxx":
		return "", false
	}
	return tag.String(), true
}

func fieldTextSHA256(text string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(text)))
	return hex.EncodeToString(sum[:])
}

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

func fieldHashes(fields []translatableField) []string {
	hashes := make([]string, len(fields))
	for i, field := range fields {
		hashes[i] = field.SHA256
	}
	return hashes
}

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

func translatedProfile(doc Document, cached map[string]string) (Document, error) {
	translate := func(value string) string {
		if out, ok := cached[fieldTextSHA256(value)]; ok {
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
	return NormalizeDocument(out)
}

func (content translationContent) validateBatch(doc Document, translated, idToHash map[string]string) (map[string]string, error) {
	batch := make(map[string]string, len(idToHash))
	for id, hash := range idToHash {
		text, ok := sanitizeTranslatedField(translated[id])
		if !ok {
			return nil, fmt.Errorf("invalid translated text for item %s", id)
		}
		batch[hash] = text
		content.cached[hash] = text
	}
	if _, err := translatedProfile(doc, content.cached); err != nil {
		return nil, err
	}
	return batch, nil
}

func sanitizeTranslatedField(value string) (string, bool) {
	var validator documentValidator
	cleaned := validator.text("translation", value, 1, maxTranslatedRunes, true)
	return cleaned, validator.err == nil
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

func loadWikiGlossary(ctx context.Context, queries *store.Queries, args TranslationArgs) []string {
	titles, err := queries.ListProfileTranslationGlossary(ctx, store.ListProfileTranslationGlossaryParams{
		TenantID: args.TenantID, OwnerActorID: args.OwnerActorID, TermLimit: maxGlossaryTerms,
	})
	if err != nil {
		return nil
	}
	seen := make(map[string]struct{})
	var terms []string
	for _, title := range titles {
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

func pruneFieldTranslationsTx(ctx context.Context, tx pgx.Tx, tenantID, actorID string, doc Document) error {
	return store.New(tx).PruneProfileFieldTranslations(ctx, store.PruneProfileFieldTranslationsParams{
		TenantID: tenantID, OwnerActorID: actorID, SourceHashes: fieldHashes(extractTranslatableFields(doc)),
	})
}
