package privatefs

import (
	"path/filepath"
	"runtime"
	"strings"
)

// Within reports lexical containment, including the directory itself. It does not resolve symlinks.
func Within(prefix, candidate string) bool {
	cleanPrefix := filepath.Clean(prefix)
	cleanCandidate := filepath.Clean(candidate)
	if runtime.GOOS == "windows" {
		cleanPrefix = strings.ToLower(cleanPrefix)
		cleanCandidate = strings.ToLower(cleanCandidate)
	}
	return cleanCandidate == cleanPrefix || strings.HasPrefix(cleanCandidate, cleanPrefix+string(filepath.Separator))
}
