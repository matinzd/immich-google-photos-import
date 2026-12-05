package archive

import (
	"archive/zip"
	"context"
	"fmt"
	"io"
	"strings"
)

// ZipSource reads entries from a single .zip archive part with random access.
type ZipSource struct {
	id   int
	path string
	rc   *zip.ReadCloser
}

// OpenZip opens a .zip archive part.
func OpenZip(id int, path string) (*ZipSource, error) {
	rc, err := zip.OpenReader(path)
	if err != nil {
		return nil, fmt.Errorf("open zip %q: %w", path, err)
	}
	return &ZipSource{
		id:   id,
		path: path,
		rc:   rc,
	}, nil
}

func (z *ZipSource) ID() int                    { return z.id }
func (z *ZipSource) Path() string               { return z.path }
func (z *ZipSource) Kind() Kind                 { return KindZip }
func (z *ZipSource) SupportsRandomAccess() bool { return true }

func (z *ZipSource) Walk(ctx context.Context, fn func(entry Entry, open func() (io.ReadCloser, error)) error) error {
	for i, f := range z.rc.File {
		if err := ctx.Err(); err != nil {
			return err
		}
		if f.FileInfo().IsDir() || strings.HasSuffix(f.Name, "/") {
			continue
		}
		// Skip symlinks or special entries.
		if !f.Mode().IsRegular() && f.Mode() != 0 {
			continue
		}

		entry := Entry{
			SourceID:   z.id,
			SourcePath: z.path,
			Kind:       KindZip,
			RawPath:    normalizeArchivePath(f.Name),
			Size:       int64(f.UncompressedSize64),
			ModTime:    f.Modified,
			EntryIndex: i,
		}
		zf := f
		if err := fn(entry, func() (io.ReadCloser, error) {
			return zf.Open()
		}); err != nil {
			return err
		}
	}
	return nil
}

func (z *ZipSource) Open(entry Entry) (io.ReadCloser, error) {
	if entry.EntryIndex < 0 || entry.EntryIndex >= len(z.rc.File) {
		return nil, fmt.Errorf("zip entry index %d out of range for %q", entry.EntryIndex, z.path)
	}
	return z.rc.File[entry.EntryIndex].Open()
}

func (z *ZipSource) Close() error {
	if z.rc == nil {
		return nil
	}
	return z.rc.Close()
}

func normalizeArchivePath(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	p = strings.TrimPrefix(p, "./")
	p = strings.TrimPrefix(p, "/")
	return p
}
