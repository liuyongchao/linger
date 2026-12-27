package artifact

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	// MaxUnpackedBytes limits the aggregate size of files extracted from one archive.
	MaxUnpackedBytes   int64 = 1024 * 1024 * 1024
	maxUnpackedEntries       = 50_000
)

var windowsReservedNamePattern = regexp.MustCompile(`^(?i)(?:CON|PRN|AUX|NUL|COM[1-9]|LPT[1-9])(?:\.|$)`)

// FileHash captures a package file digest while extracting.
type FileHash struct {
	SHA256 string
	Bytes  int64
}

// ExtractTarball extracts a bounded archive and returns hashes for files under package/.
func ExtractTarball(archivePath, destDir string) (map[string]FileHash, error) {
	file, err := os.Open(archivePath)
	if err != nil {
		return nil, fmt.Errorf("open archive: %w", err)
	}
	defer file.Close()

	gz, err := gzip.NewReader(file)
	if err != nil {
		return nil, fmt.Errorf("decompress archive: %w", err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	var totalBytes int64
	entryCount := 0
	seenFiles := make(map[string]struct{})
	streamedHashes := make(map[string]FileHash)

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read tar entry: %w", err)
		}
		entryCount++
		if entryCount > maxUnpackedEntries {
			return nil, errors.New("archive exceeds maximum entry count")
		}
		switch hdr.Typeflag {
		case tar.TypeDir, tar.TypeReg, tar.TypeRegA:
		default:
			return nil, fmt.Errorf("archive contains unsupported entry type %q for %q", hdr.Typeflag, hdr.Name)
		}
		if hdr.Size < 0 {
			return nil, errors.New("archive entry has negative size")
		}

		relPath, isRoot, ok := NormalizeArchiveEntryPath(hdr.Name, hdr.Typeflag == tar.TypeDir)
		if !ok {
			return nil, fmt.Errorf("archive contains unsafe path %q", hdr.Name)
		}
		if isRoot {
			continue
		}

		if hdr.Typeflag == tar.TypeDir {
			if err := ensureNoSymlinkDir(destDir, relPath); err != nil {
				return nil, err
			}
			continue
		}

		if _, duplicate := seenFiles[relPath]; duplicate {
			return nil, fmt.Errorf("archive contains duplicate file %q", relPath)
		}
		seenFiles[relPath] = struct{}{}

		remaining := MaxUnpackedBytes - totalBytes
		if hdr.Size > remaining {
			return nil, errors.New("archive exceeds maximum uncompressed size")
		}

		if parent := pathDirSlash(relPath); parent != "" {
			if err := ensureNoSymlinkDir(destDir, parent); err != nil {
				return nil, err
			}
		}

		targetPath := filepath.Join(destDir, filepath.FromSlash(relPath))
		mode := os.FileMode(0o600)
		if hdr.Mode&0o111 != 0 {
			mode = 0o700
		}
		outFile, err := OpenNewStagedFile(targetPath, mode)
		if err != nil {
			return nil, fmt.Errorf("create staged file %q: %w", relPath, err)
		}

		hasher := sha256.New()
		written, copyErr := io.Copy(io.MultiWriter(outFile, hasher), io.LimitReader(tr, remaining+1))
		closeErr := outFile.Close()
		if copyErr != nil {
			return nil, fmt.Errorf("extract staged file %q: %w", relPath, copyErr)
		}
		if closeErr != nil {
			return nil, fmt.Errorf("close staged file %q: %w", relPath, closeErr)
		}
		if written > remaining || written != hdr.Size {
			return nil, fmt.Errorf("staged file %q size mismatch", relPath)
		}
		totalBytes += written

		if trimmed, hasPkg := strings.CutPrefix(relPath, "package/"); hasPkg && trimmed != "" {
			streamedHashes[trimmed] = FileHash{
				SHA256: hex.EncodeToString(hasher.Sum(nil)),
				Bytes:  written,
			}
		}
	}
	return streamedHashes, nil
}

// NormalizeArchiveEntryPath checks the archive path and removes the optional root prefix.
func NormalizeArchiveEntryPath(raw string, isDir bool) (normalized string, isRoot bool, ok bool) {
	if raw == "" {
		return "", false, false
	}
	if strings.Contains(raw, "\\") || strings.Contains(raw, ":") || strings.HasPrefix(raw, "/") {
		return "", false, false
	}
	cleaned := strings.TrimPrefix(raw, "./")
	if isDir {
		cleaned = strings.TrimSuffix(cleaned, "/")
	}
	if cleaned == "" || cleaned == "." {
		if isDir {
			return "", true, true
		}
		return "", false, false
	}
	if !SafeArchivePath(cleaned) {
		return "", false, false
	}
	return cleaned, false, true
}

// SafeArchivePath also rejects Windows device names on all platforms.
func SafeArchivePath(raw string) bool {
	if !SafeRelativePath(raw) {
		return false
	}
	for seg := range strings.SplitSeq(raw, "/") {
		if windowsReservedNamePattern.MatchString(seg) {
			return false
		}
	}
	return true
}

func pathDirSlash(rel string) string {
	idx := strings.LastIndexByte(rel, '/')
	if idx < 0 {
		return ""
	}
	return rel[:idx]
}

func ensureNoSymlinkDir(root, relSlash string) error {
	current := root
	for seg := range strings.SplitSeq(relSlash, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return errors.New("unsafe directory path")
		}
		current = filepath.Join(current, seg)
		info, err := os.Lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			if mkErr := os.Mkdir(current, 0o700); mkErr != nil {
				return mkErr
			}
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("unsafe non-directory or symlink at %q", seg)
		}
	}
	return nil
}

// SafeRelativePath validates a slash-separated path relative to a private root.
func SafeRelativePath(raw string) bool {
	if raw == "" || strings.HasPrefix(raw, "/") || strings.Contains(raw, "\\") || strings.Contains(raw, ":") {
		return false
	}
	for segment := range strings.SplitSeq(raw, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
		for i := range len(segment) {
			if segment[i] < 32 {
				return false
			}
		}
		if strings.HasSuffix(segment, ".") || strings.HasSuffix(segment, " ") {
			return false
		}
	}
	return true
}
