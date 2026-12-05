package archive

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// DirSource reads entries from an already-extracted local Takeout directory.
type DirSource struct {
	id   int
	root string
}

// OpenDir prepares a local directory source.
func OpenDir(id int, root string) (*DirSource, error) {
	info, err := os.Stat(root)
	if err != nil {
		return nil, fmt.Errorf("stat directory %q: %w", root, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%q is not a directory", root)
	}
	return &DirSource{
		id:   id,
		root: root,
	}, nil
}

func (d *DirSource) ID() int                    { return d.id }
func (d *DirSource) Path() string               { return d.root }
func (d *DirSource) Kind() Kind                 { return KindDir }
func (d *DirSource) SupportsRandomAccess() bool { return true }

func (d *DirSource) Walk(ctx context.Context, fn func(entry Entry, open func() (io.ReadCloser, error)) error) error {
	idx := 0
	return filepath.WalkDir(d.root, func(fullPath string, de fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if de.IsDir() {
			return nil
		}
		if !de.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(d.root, fullPath)
		if err != nil {
			return err
		}
		info, err := de.Info()
		if err != nil {
			return err
		}

		entry := Entry{
			SourceID:   d.id,
			SourcePath: d.root,
			Kind:       KindDir,
			RawPath:    normalizeArchivePath(filepath.ToSlash(rel)),
			Size:       info.Size(),
			ModTime:    info.ModTime(),
			EntryIndex: idx,
		}
		idx++

		p := fullPath
		return fn(entry, func() (io.ReadCloser, error) {
			return os.Open(p)
		})
	})
}

func (d *DirSource) Open(entry Entry) (io.ReadCloser, error) {
	clean := filepath.Clean(filepath.FromSlash(entry.RawPath))
	if strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
		return nil, fmt.Errorf("invalid relative path %q", entry.RawPath)
	}
	return os.Open(filepath.Join(d.root, clean))
}

func (d *DirSource) Close() error { return nil }
