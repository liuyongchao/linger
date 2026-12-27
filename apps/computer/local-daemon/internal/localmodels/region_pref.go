package localmodels

import (
	"errors"
	"os"
	"time"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/platform/artifact"
)

// ErrDownloadSourceEnvForced is returned when SIMPLEX_REGION already names a
// region, so a saved preference cannot change it.
var ErrDownloadSourceEnvForced = errors.New("SIMPLEX_REGION overrides the download source")

// SetDownloadSourcePreference writes method:user to regionFile (clearing any
// legacyRegionFile), or removes both files for auto. It never touches
// $LOCALMODELS_STATE/region.json.
func SetDownloadSourcePreference(environment map[string]string, regionFile, legacyRegionFile, preference string) (artifact.DownloadSourceState, error) {
	if regionFile == "" {
		return artifact.DownloadSourceState{}, errors.New("region file is not configured")
	}
	if raw, ok := artifact.LookupEnv(environment, "SIMPLEX_REGION"); ok && artifact.ExplicitRegion(raw) != "" {
		return artifact.DownloadSourceState{}, ErrDownloadSourceEnvForced
	}
	switch preference {
	case "auto":
		if err := removeRegionFile(regionFile); err != nil {
			return artifact.DownloadSourceState{}, err
		}
		if legacyRegionFile != "" && legacyRegionFile != regionFile {
			if err := removeRegionFile(legacyRegionFile); err != nil {
				return artifact.DownloadSourceState{}, err
			}
		}
	case "cn", "global":
		if err := writeUserRegion(regionFile, preference, time.Now().UTC()); err != nil {
			return artifact.DownloadSourceState{}, err
		}
		if legacyRegionFile != "" && legacyRegionFile != regionFile {
			if err := removeRegionFile(legacyRegionFile); err != nil {
				return artifact.DownloadSourceState{}, err
			}
		}
	default:
		return artifact.DownloadSourceState{}, errors.New("preference must be auto, cn, or global")
	}
	return artifact.ReadDownloadSourceState(environment, regionFile, legacyRegionFile, time.Now().UTC()), nil
}

// RedetectDownloadSource drops Linger's probe or fallback cache. A user
// preference and an explicit environment region stay as they are, and
// $LOCALMODELS_STATE/region.json is never touched.
func RedetectDownloadSource(environment map[string]string, regionFile, legacyRegionFile string) (artifact.DownloadSourceState, error) {
	if regionFile == "" {
		return artifact.DownloadSourceState{}, errors.New("region file is not configured")
	}
	if raw, ok := artifact.LookupEnv(environment, "SIMPLEX_REGION"); ok && artifact.ExplicitRegion(raw) != "" {
		return artifact.DownloadSourceState{}, ErrDownloadSourceEnvForced
	}
	if !artifact.HasUserPreference(regionFile) {
		if err := removeRegionFile(regionFile); err != nil {
			return artifact.DownloadSourceState{}, err
		}
	}
	if legacyRegionFile != "" && legacyRegionFile != regionFile {
		if !artifact.HasUserPreference(legacyRegionFile) {
			if err := removeRegionFile(legacyRegionFile); err != nil {
				return artifact.DownloadSourceState{}, err
			}
		}
	}
	return artifact.ReadDownloadSourceState(environment, regionFile, legacyRegionFile, time.Now().UTC()), nil
}

func removeRegionFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || info.Mode().IsRegular() {
		return os.Remove(path)
	}
	return errors.New("region.json must be a file")
}

func writeUserRegion(path, region string, now time.Time) error {
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		if removeErr := os.Remove(path); removeErr != nil {
			return removeErr
		}
	}
	doc := map[string]any{
		"schema":      artifact.InstallerRegionSchema,
		"region":      region,
		"resolved_at": now.Format(time.RFC3339Nano),
		"method":      "user",
	}
	return writePrivateJSON(path, doc)
}
