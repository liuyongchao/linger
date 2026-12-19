package personalprofile

import (
	"encoding/json"
	"testing"
)

func TestNormalizeTranslationLanguage(t *testing.T) {
	t.Parallel()
	cases := []struct {
		input string
		want  string
		ok    bool
	}{
		{"", "", false},
		{"   ", "", false},
		{"en", "", false},
		{"en-US", "", false},
		{"EN-gb", "", false},
		{"eng", "", false},
		{"eng-US", "", false},
		{"123", "", false},
		{"a-b", "", false},
		{"und", "", false},
		{"qaa", "", false},
		{"fr-Qaaa", "", false},
		{"fr-XA", "", false},
		{"zxx", "", false},
		{"fra", "fr", true},
		{"x-secret", "", false},
		{"zh-CN-x-private", "", false},
		{"fr-u-nu-latn", "", false},
		{"zh-cn", "zh-CN", true},
		{"zh-CN", "zh-CN", true},
		{"zh-hans-cn", "zh-Hans-CN", true},
		{"ja", "ja", true},
		{"fr-fr", "fr-FR", true},
		{"a", "", false},
		{"zh_CN", "", false},
		{"zh--CN", "", false},
		{"zh-CN;drop", "", false},
	}
	for _, tc := range cases {
		got, ok := NormalizeTranslationLanguage(tc.input)
		if got != tc.want || ok != tc.ok {
			t.Errorf("NormalizeTranslationLanguage(%q) = (%q, %v), want (%q, %v)", tc.input, got, ok, tc.want, tc.ok)
		}
	}
}

func TestExtractAndApplyFieldTranslations(t *testing.T) {
	t.Parallel()
	doc := Document{
		Name: "Alex Chen",
		Background: Background{
			Overview: "Leads distributed systems engineering.",
			Points: []Point{
				{
					Title: "Focus",
					Text:  "Builds reliable local-first tools.",
					Items: []string{"https://example.com", "alex@example.com", "2026-03", "Distributed storage"},
				},
			},
			Timeline: []TimelineEntry{
				{
					Kind:         TimelineKindEmployment,
					Period:       "2021-Present",
					Organization: "Acme Labs",
					Place:        "Shanghai",
					Role:         "Principal Engineer",
					Description:  "Owns runtime architecture.",
					Details:      []string{"Leads distributed systems engineering."},
				},
			},
		},
		CommunicationStyle: Module{Overview: "Direct and concise."},
	}

	fields := extractTranslatableFields(doc)
	const wantUnique = 9
	if len(fields) != wantUnique {
		t.Fatalf("extractTranslatableFields() returned %d fields, want %d: %+v", len(fields), wantUnique, fields)
	}
	for _, field := range fields {
		switch field.Text {
		case "Alex Chen", "2021-Present", "employment", "https://example.com", "alex@example.com", "2026-03":
			t.Fatalf("unexpected non-translatable field extracted: %q", field.Text)
		}
	}

	cached := map[string]string{
		fieldTextSHA256("Leads distributed systems engineering."): "\u8d1f\u8d23\u5206\u5e03\u5f0f\u7cfb\u7edf\u5de5\u7a0b\u3002",
		fieldTextSHA256("Direct and concise."):                    "\u76f4\u63a5\u7b80\u6d01\u3002",
	}
	translated, err := translatedProfile(doc, cached)
	if err != nil {
		t.Fatal(err)
	}
	if translated.CommunicationStyle.Overview != "\u76f4\u63a5\u7b80\u6d01\u3002" {
		t.Fatalf("CommunicationStyle.Overview = %q", translated.CommunicationStyle.Overview)
	}
	if translated.Name != "Alex Chen" {
		t.Fatalf("Name changed to %q", translated.Name)
	}
	if translated.Background.Timeline[0].Period != "2021-Present" {
		t.Fatalf("Period changed to %q", translated.Background.Timeline[0].Period)
	}
	if translated.Background.Overview != "\u8d1f\u8d23\u5206\u5e03\u5f0f\u7cfb\u7edf\u5de5\u7a0b\u3002" {
		t.Fatalf("Background.Overview = %q", translated.Background.Overview)
	}
	if translated.Background.Timeline[0].Details[0] != "\u8d1f\u8d23\u5206\u5e03\u5f0f\u7cfb\u7edf\u5de5\u7a0b\u3002" {
		t.Fatalf("Timeline detail did not reuse cached hash: %q", translated.Background.Timeline[0].Details[0])
	}
	if translated.Background.Points[0].Title != "Focus" {
		t.Fatalf("Uncached field should stay English, got %q", translated.Background.Points[0].Title)
	}
}

func TestDecodeTranslationOutputValidation(t *testing.T) {
	t.Parallel()
	requested := []TranslationItem{
		{ID: "f1", Text: "Direct and concise."},
		{ID: "f2", Text: "Principal Engineer"},
	}

	validPayload, _ := json.Marshal(map[string]any{
		"items": []TranslationItem{
			{ID: "f1", Text: "\u76f4\u63a5\u7b80\u6d01\u3002"},
			{ID: "f2", Text: "\u9996\u5e2d\u5de5\u7a0b\u5e08"},
		},
	})
	got, err := decodeTranslationOutput(validPayload, requested)
	if err != nil {
		t.Fatalf("decodeTranslationOutput(valid) error = %v", err)
	}
	if got["f1"] != "\u76f4\u63a5\u7b80\u6d01\u3002" || got["f2"] != "\u9996\u5e2d\u5de5\u7a0b\u5e08" {
		t.Fatalf("unexpected decoded map: %+v", got)
	}

	invalidCases := []struct {
		name  string
		items []TranslationItem
	}{
		{
			name:  "missing item",
			items: []TranslationItem{{ID: "f1", Text: "ok"}},
		},
		{
			name: "duplicate id",
			items: []TranslationItem{
				{ID: "f1", Text: "ok"},
				{ID: "f1", Text: "dup"},
			},
		},
		{
			name: "heading injection",
			items: []TranslationItem{
				{ID: "f1", Text: "# Heading"},
				{ID: "f2", Text: "ok"},
			},
		},
		{
			name: "script injection",
			items: []TranslationItem{
				{ID: "f1", Text: "<script>alert(1)</script>"},
				{ID: "f2", Text: "ok"},
			},
		},
		{
			name: "image injection",
			items: []TranslationItem{
				{ID: "f1", Text: "![img](https://example.com/a.png)"},
				{ID: "f2", Text: "ok"},
			},
		},
		{
			name: "empty text",
			items: []TranslationItem{
				{ID: "f1", Text: "   "},
				{ID: "f2", Text: "ok"},
			},
		},
	}
	for _, tc := range invalidCases {
		payload, _ := json.Marshal(map[string]any{"items": tc.items})
		if _, err := decodeTranslationOutput(payload, requested); err == nil {
			t.Errorf("decodeTranslationOutput(%s) expected error, got nil", tc.name)
		}
	}
}
