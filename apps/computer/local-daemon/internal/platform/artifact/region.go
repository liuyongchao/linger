package artifact

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// Download preference schemas accepted across installer upgrades.
const (
	InstallerRegionSchema = "linger.installer-region/v1"
	LegacyRegionSchema    = "simplex.region/v1"
	probeRegionTTL        = 6 * time.Hour
	fallbackRegionTTL     = time.Hour
	maxRegionFileBytes    = 64 << 10
)

type regionRecord struct {
	Schema     string `json:"schema"`
	Region     string `json:"region"`
	ResolvedAt string `json:"resolved_at"`
	Method     string `json:"method"`
}

// DownloadSourceState is the Computer's download-source preference and the
// region currently in effect.
type DownloadSourceState struct {
	Preference      string
	EffectiveRegion string
	Method          string
	ResolvedAt      string
	EnvForced       bool
}

// ReadDownloadSourceState reports the preference without probing the network.
// Precedence: explicit SIMPLEX_REGION env, then method:user in regionFile,
// then method:user in legacyRegionFile (ahead of probe/fallback in regionFile
// so auto convergence clears legacy manual preferences), then fresh
// probe/fallback in regionFile, else auto.
func ReadDownloadSourceState(environment map[string]string, regionFile, legacyRegionFile string, now time.Time) DownloadSourceState {
	explicit := ""
	if raw, ok := LookupEnv(environment, "SIMPLEX_REGION"); ok {
		explicit = ExplicitRegion(raw)
	}
	record, ok := readRegionRecord(regionFile)
	userRecord, hasUser := regionRecord{}, false
	if ok && record.Method == "user" {
		userRecord, hasUser = record, true
	} else if legacy, legacyOK := readRegionRecord(legacyRegionFile); legacyOK && legacy.Method == "user" {
		userRecord, hasUser = legacy, true
	}
	if explicit != "" {
		preference := explicit
		if hasUser {
			preference = userRecord.Region
		}
		return DownloadSourceState{
			Preference: preference, EffectiveRegion: explicit, Method: "env", EnvForced: true,
		}
	}
	if hasUser {
		return DownloadSourceState{
			Preference: userRecord.Region, EffectiveRegion: userRecord.Region, Method: "user",
			ResolvedAt: userRecord.ResolvedAt,
		}
	}
	if ok && regionRecordFresh(record, now) && (record.Method == "probe" || record.Method == "fallback") {
		return DownloadSourceState{
			Preference: "auto", EffectiveRegion: record.Region,
			Method: record.Method, ResolvedAt: record.ResolvedAt,
		}
	}
	return DownloadSourceState{Preference: "auto"}
}

// RegionFiles returns the installer's current and legacy preference paths.
func RegionFiles(home string) (string, string) {
	if home == "" {
		return "", ""
	}
	return filepath.Join(home, "installer", "region.json"), filepath.Join(home, "runtime", "region.json")
}

// RuntimeRegion resolves the instance preference for a managed runtime directory.
// Custom install roots must not inherit settings from an unrelated parent.
func RuntimeRegion(environment map[string]string, runtimeDir string, now time.Time) string {
	var user, legacy string
	name := filepath.Base(runtimeDir)
	if filepath.IsAbs(runtimeDir) && (name == "runtime" || runtime.GOOS == "windows" && strings.EqualFold(name, "runtime")) {
		user, legacy = RegionFiles(filepath.Dir(runtimeDir))
	}
	return ReadDownloadSourceState(environment, user, legacy, now).EffectiveRegion
}

// LookupEnv looks up an environment setting with deterministic case folding.
func LookupEnv(environment map[string]string, canonical string) (string, bool) {
	if value, ok := environment[canonical]; ok {
		return value, true
	}
	var matchedKey string
	found := false
	for key := range environment {
		if !strings.EqualFold(key, canonical) {
			continue
		}
		if !found || key < matchedKey {
			matchedKey = key
			found = true
		}
	}
	if !found {
		return "", false
	}
	return environment[matchedKey], true
}

// ExplicitRegion returns a recognized mirror preference.
func ExplicitRegion(raw string) string {
	switch strings.TrimSpace(raw) {
	case "cn":
		return "cn"
	case "global":
		return "global"
	default:
		return ""
	}
}

// HasUserPreference distinguishes manual choices from expiring probe results.
func HasUserPreference(path string) bool {
	record, ok := readRegionRecord(path)
	return ok && record.Method == "user"
}

func readRegionRecord(path string) (regionRecord, bool) {
	if path == "" {
		return regionRecord{}, false
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxRegionFileBytes {
		return regionRecord{}, false
	}
	file, err := os.Open(path)
	if err != nil {
		return regionRecord{}, false
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, maxRegionFileBytes))
	if err != nil {
		return regionRecord{}, false
	}
	var rec regionRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return regionRecord{}, false
	}
	if (rec.Schema != InstallerRegionSchema && rec.Schema != LegacyRegionSchema) || (rec.Region != "cn" && rec.Region != "global") {
		return regionRecord{}, false
	}
	switch rec.Method {
	case "env", "user", "probe", "fallback":
	default:
		return regionRecord{}, false
	}
	if _, err := time.Parse(time.RFC3339Nano, rec.ResolvedAt); err != nil {
		return regionRecord{}, false
	}
	return rec, true
}

func regionRecordFresh(rec regionRecord, now time.Time) bool {
	if rec.Method == "user" || rec.Method == "env" {
		return true
	}
	resolvedAt, err := time.Parse(time.RFC3339Nano, rec.ResolvedAt)
	if err != nil {
		return false
	}
	age := now.Sub(resolvedAt)
	limit := probeRegionTTL
	if rec.Method == "fallback" {
		limit = fallbackRegionTTL
	}
	return age >= 0 && age < limit
}
