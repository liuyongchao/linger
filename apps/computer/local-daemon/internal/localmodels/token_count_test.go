package localmodels

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMessagesPromptExceedsContext(t *testing.T) {
	token := strings.Repeat("t", 40)
	prefix := fmt.Sprintf(`{"model_id":%q,"instance_id":%q,`, testModel, testLoadID)
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{"at limit", 200, prefix + `"input_tokens":32768}`, true},
		{"fits", 200, prefix + `"input_tokens":32767}`, false},
		{"unsupported", 404, prefix + `"input_tokens":38749}`, false},
		{"bad response", 200, prefix + `"input_tokens":38749}junk`, false},
		{"missing count", 200, prefix + `"unsupported":true}`, false},
		{"redirect", 307, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/runtimes/"+testModel+"/count-tokens" || r.Header.Get(kitInstanceHeader) != testLoadID || r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer "+token {
					t.Error("unexpected token counter request")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				var body struct{ System, Input string }
				if json.NewDecoder(r.Body).Decode(&body) != nil || body.System != "Answer." || body.Input != "Question" {
					t.Error("counter did not receive the model and prompt")
				}
				if tc.status == 307 {
					w.Header().Set("Location", "/elsewhere")
				}
				w.WriteHeader(tc.status)
				if _, err := fmt.Fprint(w, tc.body); err != nil {
					t.Errorf("write fixture response: %v", err)
				}
			}))
			defer server.Close()
			client, err := NewKitClient(server.URL, token)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			spec := DirectPiModelSpec{libraryID: testModel, kit: client, ContextTokens: 32768, runtime: runtimeObservation{countTokens: true, instanceID: testLoadID}}
			if got := spec.MessagesPromptExceedsContext(t.Context(), "Answer.", "Question"); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}
