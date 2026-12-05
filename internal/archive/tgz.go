package archive

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"os"
)

const tgzReadBufferSize = 256 * 1024

// TgzSource streams entries from a .tgz or .tar.gz archive part.
type TgzSource struct {
	id   int
	path string
}

// OpenTgz validates and prepares a .tgz / .tar.gz archive part.
func OpenTgz(id int, path string) (*TgzSource, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open tgz %q: %w", path, err)
	}
	gz, err := gzip.NewReader(f)
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("invalid gzip archive %q: %w", path, err)
	}
	_ = gz.Close()
	_ = f.Close()

	return &TgzSource{
		id:   id,
		path: path,
	}, nil
}

func (t *TgzSource) ID() int                    { return t.id }
func (t *TgzSource) Path() string               { return t.path }
func (t *TgzSource) Kind() Kind                 { return KindTgz }
func (t *TgzSource) SupportsRandomAccess() bool { return false }

func (t *TgzSource) Walk(ctx context.Context, fn func(entry Entry, open func() (io.ReadCloser, error)) error) error {
	f, err := os.Open(t.path)
	if err != nil {
		return fmt.Errorf("open tgz %q: %w", t.path, err)
	}
	defer f.Close()

	br := bufio.NewReaderSize(f, tgzReadBufferSize)
	gz, err := gzip.NewReader(br)
	if err != nil {
		return fmt.Errorf("gzip reader %q: %w", t.path, err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	idx := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read tar entry in %q: %w", t.path, err)
		}

		currentIdx := idx
		idx++

		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
			continue
		}

		entry := Entry{
			SourceID:   t.id,
			SourcePath: t.path,
			Kind:       KindTgz,
			RawPath:    normalizeArchivePath(hdr.Name),
			Size:       hdr.Size,
			ModTime:    hdr.ModTime,
			EntryIndex: currentIdx,
		}

		opened := false
		if err := fn(entry, func() (io.ReadCloser, error) {
			if opened {
				return nil, fmt.Errorf("tgz entry %q already opened during walk", entry.RawPath)
			}
			opened = true
			return io.NopCloser(tr), nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// StreamSelected performs a single sequential pass through the .tgz archive and invokes fn
// only for entries whose EntryIndex is present in wanted.
func (t *TgzSource) StreamSelected(ctx context.Context, wanted map[int]bool, fn func(entry Entry, r io.Reader) error) error {
	if len(wanted) == 0 {
		return nil
	}
	remaining := len(wanted)
	return t.Walk(ctx, func(entry Entry, open func() (io.ReadCloser, error)) error {
		if !wanted[entry.EntryIndex] {
			return nil
		}
		rc, err := open()
		if err != nil {
			return err
		}
		defer rc.Close()

		if err := fn(entry, rc); err != nil {
			return err
		}
		remaining--
		if remaining == 0 {
			return errStopWalk
		}
		return nil
	})
}

var errStopWalk = fmt.Errorf("stop walk")

// WalkSelected wraps StreamSelected and suppresses the internal early-exit sentinel.
func (t *TgzSource) WalkSelected(ctx context.Context, wanted map[int]bool, fn func(entry Entry, r io.Reader) error) error {
	err := t.StreamSelected(ctx, wanted, fn)
	if err == errStopWalk {
		return nil
	}
	return err
}

func (t *TgzSource) Open(entry Entry) (io.ReadCloser, error) {
	return nil, fmt.Errorf("random access Open not supported for tgz source %q; use WalkSelected", t.path)
}

func (t *TgzSource) Close() error { return nil }
