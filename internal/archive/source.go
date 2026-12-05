package archive

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Kind identifies the underlying storage format of a Takeout part.
type Kind string

const (
	KindZip Kind = "zip"
	KindTgz Kind = "tgz"
	KindDir Kind = "dir"
)

// Entry describes a single regular file discovered within a Source.
type Entry struct {
	SourceID   int
	SourcePath string
	Kind       Kind
	// RawPath is the slash-separated path inside the archive or relative to the directory root.
	RawPath    string
	Size       int64
	ModTime    time.Time
	EntryIndex int
}

// Source represents a single Google Takeout input (a .zip part, a .tgz/.tar.gz part, or a directory).
type Source interface {
	ID() int
	Path() string
	Kind() Kind
	SupportsRandomAccess() bool
	// Walk iterates over every regular file in the source.
	// The open function opens the entry's contents and may only be called during the callback.
	Walk(ctx context.Context, fn func(entry Entry, open func() (io.ReadCloser, error)) error) error
	// Open opens an entry directly by reference. Only supported when SupportsRandomAccess() is true.
	Open(entry Entry) (io.ReadCloser, error)
	Close() error
}

// IsArchiveFile reports whether name has a supported archive extension (.zip, .tgz, .tar.gz).
func IsArchiveFile(name string) (Kind, bool) {
	lower := strings.ToLower(name)
	switch {
	case strings.HasSuffix(lower, ".zip"):
		return KindZip, true
	case strings.HasSuffix(lower, ".tgz"), strings.HasSuffix(lower, ".tar.gz"):
		return KindTgz, true
	default:
		return "", false
	}
}

// Discover resolves user-supplied paths (archive files, directories of archives, or extracted directories)
// into an ordered slice of Sources.
func Discover(paths []string) ([]Source, error) {
	sources, _, err := DiscoverWithWarnings(paths)
	return sources, err
}

// DiscoverWithWarnings resolves user-supplied paths and also returns any non-fatal discovery warnings.
func DiscoverWithWarnings(paths []string) ([]Source, []string, error) {
	if len(paths) == 0 {
		return nil, nil, fmt.Errorf("no input paths provided")
	}

	type candidate struct {
		path string
		kind Kind
	}

	seen := make(map[string]bool)
	var candidates []candidate
	var warnings []string

	addCandidate := func(p string, k Kind) error {
		abs, err := filepath.Abs(p)
		if err != nil {
			return fmt.Errorf("resolve path %q: %w", p, err)
		}
		if seen[abs] {
			return nil
		}
		seen[abs] = true
		candidates = append(candidates, candidate{path: abs, kind: k})
		return nil
	}

	for _, raw := range paths {
		info, err := os.Stat(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("stat %q: %w", raw, err)
		}

		if !info.IsDir() {
			k, ok := IsArchiveFile(raw)
			if !ok {
				return nil, nil, fmt.Errorf("unsupported archive file %q (expected .zip, .tgz, or .tar.gz)", raw)
			}
			if err := addCandidate(raw, k); err != nil {
				return nil, nil, err
			}
			continue
		}

		// Directory: check if it contains archive files directly (e.g. a downloads folder with takeout parts).
		dirEntries, err := os.ReadDir(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("read directory %q: %w", raw, err)
		}

		var archiveFiles []candidate
		hasNonArchiveTakeoutContent := false
		for _, de := range dirEntries {
			name := de.Name()
			if strings.HasPrefix(name, ".") {
				continue
			}
			if !de.IsDir() {
				if k, ok := IsArchiveFile(name); ok {
					archiveFiles = append(archiveFiles, candidate{
						path: filepath.Join(raw, name),
						kind: k,
					})
					continue
				}
			}
			// Check if this directory looks like an already-extracted Takeout directory.
			lower := strings.ToLower(name)
			if de.IsDir() && (lower == "takeout" || strings.Contains(lower, "google photo") || strings.Contains(lower, "google foto") || strings.HasPrefix(lower, "photos from ")) {
				hasNonArchiveTakeoutContent = true
			}
		}

		if len(archiveFiles) > 0 && !hasNonArchiveTakeoutContent {
			sort.Slice(archiveFiles, func(i, j int) bool {
				return archiveFiles[i].path < archiveFiles[j].path
			})
			for _, af := range archiveFiles {
				if err := addCandidate(af.path, af.kind); err != nil {
					return nil, nil, err
				}
			}
		} else {
			if len(archiveFiles) > 0 && hasNonArchiveTakeoutContent {
				warnings = append(warnings, fmt.Sprintf("directory %q contains both extracted Takeout folders and %d archive file(s); scanning extracted folders only (pass archive files explicitly to scan them instead)", raw, len(archiveFiles)))
			}
			if err := addCandidate(raw, KindDir); err != nil {
				return nil, nil, err
			}
		}
	}

	sources := make([]Source, 0, len(candidates))
	for i, c := range candidates {
		var (
			src Source
			err error
		)
		switch c.kind {
		case KindZip:
			src, err = OpenZip(i, c.path)
		case KindTgz:
			src, err = OpenTgz(i, c.path)
		case KindDir:
			src, err = OpenDir(i, c.path)
		default:
			err = fmt.Errorf("unknown source kind %q", c.kind)
		}
		if err != nil {
			for _, opened := range sources {
				_ = opened.Close()
			}
			return nil, nil, err
		}
		sources = append(sources, src)
	}

	return sources, warnings, nil
}
