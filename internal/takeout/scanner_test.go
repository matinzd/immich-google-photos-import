package takeout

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

	"github.com/matinzd/immich-google-photos-import/internal/archive"
)

func TestSidecarMatcherEdgeCases(t *testing.T) {
	idx := NewDirSidecarIndex()

	// 1. Modern supplemental-metadata.json
	idx.Add("IMG_0001.JPG.supplemental-metadata.json", SidecarJSON{
		Title:       "IMG_0001.JPG",
		Description: "modern exact",
	})
	// 2. Legacy .json
	idx.Add("IMG_0002.png.json", SidecarJSON{
		Title:       "IMG_0002.png",
		Description: "legacy exact",
	})
	// 3. Shifted duplicate counter
	idx.Add("IMG_0003.jpg.supplemental-metadata(1).json", SidecarJSON{
		Title:       "IMG_0003.jpg",
		Description: "shifted duplicate",
	})
	// 4. Truncated supplemental-metadata (46 char limit)
	idx.Add("PXL_20230806_181530412.PORTRAIT.jpg.supplement.json", SidecarJSON{
		Title:       "PXL_20230806_181530412.PORTRAIT.jpg",
		Description: "truncated supplemental",
	})
	// 5. Truncated inside extension + shifted duplicate counter
	idx.Add("very_long_camera_photo_filename_2023_08_06_181(2).json", SidecarJSON{
		Title:       "very_long_camera_photo_filename_2023_08_06_181530.jpg",
		Description: "truncated with dup",
	})
	// 6. Sanitized special characters in disk filename vs original title in JSON
	idx.Add("photo_1_2.jpg.suppl.json", SidecarJSON{
		Title:       "photo#1%2.jpg",
		Description: "sanitized chars",
	})
	// 7. Extension-dropped legacy JSON
	idx.Add("IMG_0007.json", SidecarJSON{
		Title:       "IMG_0007.jpg",
		Description: "ext dropped",
	})

	tests := []struct {
		media    string
		wantDesc string
	}{
		{"IMG_0001.JPG", "modern exact"},
		{"IMG_0001-edited.JPG", "modern exact"},
		{"IMG_0001-bearbeitet.JPG", "modern exact"},
		{"IMG_0002.png", "legacy exact"},
		{"IMG_0003(1).jpg", "shifted duplicate"},
		{"PXL_20230806_181530412.PORTRAIT.jpg", "truncated supplemental"},
		{"very_long_camera_photo_filename_2023_08_06_181530(2).jpg", "truncated with dup"},
		{"photo_1_2.jpg", "sanitized chars"},
		{"IMG_0007.jpg", "ext dropped"},
	}

	for _, tc := range tests {
		sc, ok := idx.Match(tc.media)
		if !ok {
			t.Errorf("Match(%q) failed; expected description %q", tc.media, tc.wantDesc)
			continue
		}
		if sc.Description != tc.wantDesc {
			t.Errorf("Match(%q) description = %q, want %q", tc.media, sc.Description, tc.wantDesc)
		}
	}

	// Ensure non-matching file does not falsely match a short prefix or duplicate.
	if _, ok := idx.Match("IMG_0003.jpg"); ok {
		t.Errorf("IMG_0003.jpg should NOT match IMG_0003.jpg.supplemental-metadata(1).json")
	}
	if _, ok := idx.Match("UNRELATED.jpg"); ok {
		t.Errorf("UNRELATED.jpg should not match any sidecar")
	}
}

func TestMultiPartCrossArchiveScan(t *testing.T) {
	dir := t.TempDir()

	// Part 1 (.zip): has media in year folder, Live Photo .HEIC, edited photo, and a non-Photos Drive file.
	writeZip(t, filepath.Join(dir, "takeout-001.zip"), map[string]string{
		"Takeout/Google Photos/Photos from 2023/beach.jpg":        "beach-jpeg-bytes",
		"Takeout/Google Photos/Photos from 2023/beach-edited.jpg": "beach-edited-bytes",
		"Takeout/Google Photos/Photos from 2023/live.HEIC":        "live-heic-bytes",
		"Takeout/Google Photos/Trash/deleted.jpg":                 "deleted-bytes",
		"Takeout/Google Photos/Archive/old_receipt.jpg":           "receipt-bytes",
		"Takeout/Drive/not_a_google_photo.jpg":                    "drive-bytes",
		"__MACOSX/Takeout/Google Photos/._beach.jpg":              "junk",
	})

	// Part 2 (.tgz): has sidecars for Part 1's photos, Live Photo .MP4, and an album copy of beach.jpg!
	writeTgz(t, filepath.Join(dir, "takeout-002.tgz"), map[string]string{
		"Takeout/Google Photos/Photos from 2023/beach.jpg.supplemental-metadata.json": `{
			"title": "beach.jpg",
			"description": "Summer sunset",
			"photoTakenTime": {"timestamp": "1691345730"},
			"geoData": {"latitude": 37.7749, "longitude": -122.4194},
			"favorited": true
		}`,
		"Takeout/Google Photos/Photos from 2023/live.MP4": "live-mp4-bytes",
		"Takeout/Google Photos/Photos from 2023/live.HEIC.supplemental-metadata.json": `{
			"title": "live.HEIC",
			"photoTakenTime": {"timestamp": "1691400000"}
		}`,
		"Takeout/Google Photos/Summer 2023/metadata.json": `{
			"title": "Summer Vacation 2023!",
			"description": "Best trip ever"
		}`,
		// Duplicate copy of beach.jpg inside album folder -> must deduplicate by SHA-1 and attach album!
		"Takeout/Google Photos/Summer 2023/beach.jpg": "beach-jpeg-bytes",
		// Untitled album should be ignored by default, while its unique photo is still imported.
		"Takeout/Google Photos/Untitled/metadata.json": `{"title": "Untitled"}`,
		"Takeout/Google Photos/Untitled/solo.jpg":      "solo-bytes",
	})

	sources, err := archive.Discover([]string{dir})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	defer func() {
		for _, s := range sources {
			_ = s.Close()
		}
	}()

	plan, err := Scan(context.Background(), sources, ScanOptions{}, nil)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}

	// Expected unique assets:
	// 1. beach.jpg (deduped across Photos from 2023 + Summer 2023)
	// 2. beach-edited.jpg (stacked with beach.jpg, inherits beach.jpg sidecar!)
	// 3. live.HEIC (paired with live.MP4)
	// 4. live.MP4 (inherits live.HEIC sidecar!)
	// 5. old_receipt.jpg (archived=true)
	// 6. solo.jpg (from Untitled folder)
	// Skipped: deleted.jpg (Trash), not_a_google_photo.jpg (Drive), ._beach.jpg (__MACOSX)
	if plan.Stats.UniqueAssets != 6 {
		t.Fatalf("expected 6 unique assets, got %d (stats: %+v)", plan.Stats.UniqueAssets, plan.Stats)
	}
	if plan.Stats.DuplicateCopies != 1 {
		t.Errorf("expected 1 duplicate copy merged, got %d", plan.Stats.DuplicateCopies)
	}
	if plan.Stats.SkippedTrashed != 1 {
		t.Errorf("expected 1 skipped trashed, got %d", plan.Stats.SkippedTrashed)
	}
	if plan.Stats.LivePhotoPairs != 1 {
		t.Errorf("expected 1 Live Photo pair, got %d", plan.Stats.LivePhotoPairs)
	}
	if plan.Stats.EditedStacks != 1 {
		t.Errorf("expected 1 edited stack, got %d", plan.Stats.EditedStacks)
	}
	if len(plan.Albums) != 1 || plan.Albums[0].Name != "Summer Vacation 2023!" || plan.Albums[0].Description != "Best trip ever" {
		t.Fatalf("unexpected albums: %+v", plan.Albums)
	}

	byName := make(map[string]*UniqueAsset)
	for _, a := range plan.Assets {
		byName[a.Filename] = a
	}

	beach := byName["beach.jpg"]
	if beach == nil {
		t.Fatal("missing beach.jpg")
	}
	if beach.Description != "Summer sunset" || !beach.IsFavorite || !beach.HasGeo || beach.Latitude != 37.7749 {
		t.Errorf("beach.jpg metadata mismatch: %+v", beach)
	}
	if beach.TakenAt.Unix() != 1691345730 {
		t.Errorf("beach.jpg TakenAt = %v, want unix 1691345730", beach.TakenAt)
	}
	if len(beach.Albums) != 1 || beach.Albums[0] != "Summer Vacation 2023!" {
		t.Errorf("beach.jpg albums = %v", beach.Albums)
	}
	// PrimaryEntry should prefer the random-access .zip copy over the .tgz copy.
	if beach.PrimaryEntry.Kind != archive.KindZip {
		t.Errorf("expected beach.jpg to prefer zip source, got %s", beach.PrimaryEntry.Kind)
	}

	edited := byName["beach-edited.jpg"]
	if edited == nil {
		t.Fatal("missing beach-edited.jpg")
	}
	if !edited.MatchedSidecar || edited.Description != "Summer sunset" {
		t.Errorf("beach-edited.jpg should inherit beach.jpg sidecar, got %+v", edited)
	}
	if edited.OriginalOfEditedSHA1 != beach.SHA1Hex {
		t.Errorf("beach-edited.jpg not linked to original beach.jpg")
	}

	liveImg := byName["live.HEIC"]
	liveVid := byName["live.MP4"]
	if liveImg == nil || liveVid == nil {
		t.Fatal("missing live photo pair")
	}
	if liveImg.LivePhotoVideoSHA1 != liveVid.SHA1Hex || !liveVid.IsLivePhotoVideo {
		t.Errorf("live photo pair not linked properly")
	}
	if !liveVid.MatchedSidecar || liveVid.TakenAt.Unix() != 1691400000 {
		t.Errorf("live.MP4 should inherit live.HEIC sidecar timestamp, got %+v", liveVid)
	}

	receipt := byName["old_receipt.jpg"]
	if receipt == nil || !receipt.IsArchived {
		t.Errorf("old_receipt.jpg should be marked archived: %+v", receipt)
	}
}

func TestExtractedMultiPartLayoutAndLocalizedFeatures(t *testing.T) {
	root := t.TempDir()

	// Simulate extracting takeout-001.zip and takeout-002.zip into sibling subdirectories,
	// using an unlisted localized Google Photos root name ("Google Photos CustomLocale"),
	// localized album metadata ("Metadaten.json"), a user album literally named "Archive",
	// a pre-1970 timestamp, and a Drive photo that must be skipped!
	files := map[string]string{
		"takeout-001/Takeout/Google Photos CustomLocale/Photos from 1965/vintage.jpg": "vintage-bytes",
		"takeout-002/Takeout/Google Photos CustomLocale/Photos from 1965/vintage.jpg.supplemental-metadata.json": `{
			"title": "vintage.jpg",
			"description": "Family scan from 1965",
			"photoTakenTime": {"timestamp": "-157766400"}
		}`,
		"takeout-001/Takeout/Google Photos CustomLocale/Archive/Metadaten.json": `{"title": "Archive", "description": "My project archive", "access": "PRIVATE"}`,
		"takeout-001/Takeout/Google Photos CustomLocale/Archive/project.jpg":    "project-bytes",
		"takeout-001/Takeout/Drive/spreadsheet_chart.png":                       "drive-png-bytes",
	}

	for rel, content := range files {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	sources, err := archive.Discover([]string{root})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	plan, err := Scan(context.Background(), sources, ScanOptions{}, nil)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}

	if plan.Stats.UniqueAssets != 2 {
		t.Fatalf("expected 2 unique assets (excluding Drive), got %d", plan.Stats.UniqueAssets)
	}

	byName := make(map[string]*UniqueAsset)
	for _, a := range plan.Assets {
		byName[a.Filename] = a
	}

	vintage := byName["vintage.jpg"]
	if vintage == nil || !vintage.MatchedSidecar {
		t.Fatalf("expected vintage.jpg to match sidecar across extracted parts: %+v", vintage)
	}
	if vintage.TakenAt.Year() != 1965 {
		t.Errorf("expected pre-1970 year 1965, got %v", vintage.TakenAt)
	}

	proj := byName["project.jpg"]
	if proj == nil {
		t.Fatal("missing project.jpg")
	}
	if proj.IsArchived {
		t.Errorf("user album named 'Archive' with Metadaten.json must NOT mark assets as archived")
	}
	if len(proj.Albums) != 1 || proj.Albums[0] != "Archive" {
		t.Errorf("expected project.jpg in album 'Archive', got %v", proj.Albums)
	}
}

func writeZip(t *testing.T, path string, files map[string]string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	for name, content := range files {
		w, err := zw.CreateHeader(&zip.FileHeader{
			Name:     name,
			Method:   zip.Deflate,
			Modified: time.Date(2023, 1, 1, 0, 0, 0, 0, time.UTC),
		})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(w, content)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
}

func writeTgz(t *testing.T, path string, files map[string]string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)
	for name, content := range files {
		err := tw.WriteHeader(&tar.Header{
			Name:    name,
			Mode:    0o644,
			Size:    int64(len(content)),
			ModTime: time.Date(2023, 1, 1, 0, 0, 0, 0, time.UTC),
		})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(tw, content)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
}
