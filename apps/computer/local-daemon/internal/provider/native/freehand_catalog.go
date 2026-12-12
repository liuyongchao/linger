package native

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// ProbeFreeHandConfiguration reads the managed account's configured provider.
// FreeHand's status exit code accepts credentials for any provider, so it cannot
// prove that the provider selected for new sessions has credentials.
func ProbeFreeHandConfiguration(environment map[string]string) (ModelList, bool, error) {
	home := environment["FREEHAND_HOME"]
	if !filepath.IsAbs(home) {
		return ModelList{}, false, errors.New("FreeHand managed account home is unavailable")
	}
	var config struct {
		Provider  string          `json:"provider"`
		Model     string          `json:"model"`
		Auth      string          `json:"auth"`
		APIBase   string          `json:"api_base"`
		APIKeyEnv string          `json:"api_key_env"`
		Gateway   json.RawMessage `json:"gateway"`
	}
	if err := readFreeHandConfig(filepath.Join(home, "config.json"), &config); err != nil {
		return ModelList{}, false, err
	}
	var auth struct {
		Active   string `json:"active"`
		Accounts map[string]struct {
			RefreshToken string `json:"refresh_token"`
			PlanUsage    bool   `json:"plan_usage"`
		} `json:"accounts"`
		APIKeys map[string]string `json:"api_keys"`
	}
	if err := readFreeHandConfig(filepath.Join(home, "auth.json"), &auth); err != nil {
		return ModelList{}, false, err
	}
	provider := config.Provider
	if provider == "" {
		provider = "openai-responses"
	}
	mode := config.Auth
	if mode == "" {
		mode = "auto"
	}
	keyName, base := config.APIKeyEnv, "https://api.openai.com/v1"
	switch provider {
	case "openai-responses", "openai-chat":
		if keyName == "" {
			keyName = "OPENAI_API_KEY"
		}
	case "anthropic":
		base = "https://api.anthropic.com"
		if keyName == "" {
			keyName = "ANTHROPIC_API_KEY"
		}
	default:
		return ModelList{}, false, errors.New("FreeHand configured provider cannot be verified")
	}
	if mode == "google" {
		return ModelList{}, false, errors.New("FreeHand Google credentials cannot be verified")
	}
	if len(config.Gateway) > 0 && string(config.Gateway) != "null" {
		return ModelList{}, false, errors.New("FreeHand gateway credentials cannot be verified")
	}
	ready := mode == "none" || provider == "openai-chat" ||
		(config.APIBase != "" && strings.TrimRight(config.APIBase, "/") != base)
	if !ready && provider == "openai-responses" && (mode == "auto" || mode == "chatgpt") {
		account := auth.Accounts[auth.Active]
		ready = account.RefreshToken != "" && account.PlanUsage
	}
	if !ready && (mode == "auto" || mode == "api_key") {
		ready = strings.TrimSpace(environment[keyName]) != "" || strings.TrimSpace(auth.APIKeys[keyName]) != ""
	}
	return ModelList{Models: []ModelOption{{ID: "freehand-default", Label: "FreeHand configured model", Provider: provider, Default: true}}}, ready, nil
}

func readFreeHandConfig(path string, target any) error {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return errors.New("FreeHand managed configuration could not be read")
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, 1024*1024+1))
	if err != nil || len(data) > 1024*1024 || len(data) == 0 || data[0] == '[' {
		return errors.New("FreeHand managed configuration is invalid")
	}
	if strings.TrimSpace(string(data)) == "null" || json.Unmarshal(data, target) != nil {
		return errors.New("FreeHand managed configuration is invalid")
	}
	return nil
}
