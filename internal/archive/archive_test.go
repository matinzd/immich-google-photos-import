package archive

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func createTestZip(t *testing.T, path string, files map[string]string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create zip: %v", err)
	}
	defer f.Close()

	zw := zip.NewWriter(f)
	for name, content := range files {
		hdr := &zip.FileHeader{
			Name:     name,
			Method:   zip.Deflate,
			Modified: time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC),
		}
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := io.WriteString(w, content); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
}

func createTestTgz(t *testing.T, path string, files map[string]string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create tgz: %v", err)
	}
	defer f.Close()

	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)
	for name, content := range files {
		hdr := &tar.Header{
			Name:    name,
			Mode:    0o644,
			Size:    int64(len(content)),
			ModTime: time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("tar header %s: %v", name, err)
		}
		if _, err := io.WriteString(tw, content); err != nil {
			t.Fatalf("tar write %s: %v", name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
}

func TestDiscoverDirectoryOfMultiPartArchives(t *testing.T) {
	dir := t.TempDir()
	createTestZip(t, filepath.Join(dir, "takeout-001.zip"), map[string]string{
		"Takeout/Google Photos/Photos from 2023/a.jpg": "photo-a",
	})
	createTestTgz(t, filepath.Join(dir, "takeout-002.tgz"), map[string]string{
		"Takeout/Google Photos/Photos from 2023/b.jpg": "photo-b",
	})
	createTestTgz(t, filepath.Join(dir, "takeout-003.tar.gz"), map[string]string{
		"Takeout/Google Photos/Photos from 2023/c.jpg": "photo-c",
	})

	sources, err := Discover([]string{dir})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	defer func() {
		for _, s := range sources {
			_ = s.Close()
		}
	}()

	if len(sources) != 3 {
		t.Fatalf("expected 3 sources, got %d", len(sources))
	}
	if sources[0].Kind() != KindZip || sources[1].Kind() != KindTgz || sources[2].Kind() != KindTgz {
		t.Fatalf("unexpected source kinds: %v, %v, %v", sources[0].Kind(), sources[1].Kind(), sources[2].Kind())
	}

	got := make(map[string]string)
	for _, s := range sources {
		err := s.Walk(context.Background(), func(entry Entry, open func() (io.ReadCloser, error)) error {
			rc, err := open()
			if err != nil {
				return err
			}
			defer rc.Close()
			b, err := io.ReadAll(rc)
			if err != nil {
				return err
			}
			got[entry.RawPath] = string(b)

			if s.SupportsRandomAccess() {
				rc2, err := s.Open(entry)
				if err != nil {
					return err
				}
				defer rc2.Close()
				b2, err := io.ReadAll(rc2)
				if err != nil {
					return err
				}
				if string(b2) != string(b) {
					t.Errorf("random access mismatch for %s", entry.RawPath)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", s.Path(), err)
		}
	}

	if len(got) != 3 {
		t.Fatalf("expected 3 files across parts, got %d: %v", len(got), got)
	}
	if got["Takeout/Google Photos/Photos from 2023/a.jpg"] != "photo-a" ||
		got["Takeout/Google Photos/Photos from 2023/b.jpg"] != "photo-b" ||
		got["Takeout/Google Photos/Photos from 2023/c.jpg"] != "photo-c" {
		t.Fatalf("unexpected contents: %v", got)
	}
}

func TestTgzWalkSelected(t *testing.T) {
	dir := t.TempDir()
	tgzPath := filepath.Join(dir, "part.tgz")
	createTestTgz(t, tgzPath, map[string]string{
		"a.jpg": "aaa",
		"b.jpg": "bbb",
		"c.jpg": "ccc",
	})

	src, err := OpenTgz(0, tgzPath)
	if err != nil {
		t.Fatalf("OpenTgz: %v", err)
	}
	defer src.Close()

	wanted := make(map[int]bool)
	err = src.Walk(context.Background(), func(entry Entry, _ func() (io.ReadCloser, error)) error {
		if entry.RawPath == "b.jpg" {
			wanted[entry.EntryIndex] = true
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Walk: %v", err)
	}

	var readContent string
	count := 0
	err = src.WalkSelected(context.Background(), wanted, func(entry Entry, r io.Reader) error {
		count++
		b, err := io.ReadAll(r)
		if err != nil {
			return err
		}
		readContent = string(b)
		return nil
	})
	if err != nil {
		t.Fatalf("WalkSelected: %v", err)
	}
	if count != 1 || readContent != "bbb" {
		t.Fatalf("expected 1 selected entry with 'bbb', got count=%d content=%q", count, readContent)
	}
}

func TestDiscoverExtractedTakeoutDir(t *testing.T) {
	dir := t.TempDir()
	photoDir := filepath.Join(dir, "Takeout", "Google Photos", "Photos from 2024")
	if err := os.MkdirAll(photoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(photoDir, "img.jpg"), []byte("jpegdata"), 0o644); err != nil {
		t.Fatal(err)
	}

	sources, err := Discover([]string{dir})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(sources) != 1 || sources[0].Kind() != KindDir {
		t.Fatalf("expected 1 Dir source, got %+v", sources)
	}
}
