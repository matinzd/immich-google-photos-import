package importer

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/matinzd/immich-google-photos-import/internal/archive"
	"github.com/matinzd/immich-google-photos-import/internal/immich"
	"github.com/matinzd/immich-google-photos-import/internal/takeout"
)

type mockImmichServer struct {
	mu               sync.Mutex
	existingByB64    map[string]string // sha1Base64 -> assetID
	uploadedByID     map[string]uploadedRecord
	updatedMetaByID  map[string]map[string]any
	albums           map[string]*mockAlbum // id -> album
	stacks           [][]string
	nextAssetSeq     int
	nextAlbumSeq     int
	uploadOrder      []string
	mutationRequests int
}

type uploadedRecord struct {
	Filename         string
	Checksum         string
	IsFavorite       string
	Visibility       string
	LivePhotoVideoID string
	Bytes            []byte
}

type mockAlbum struct {
	ID          string
	Name        string
	Description string
	AssetIDs    []string
}

func newMockImmichServer() *mockImmichServer {
	return &mockImmichServer{
		existingByB64:   make(map[string]string),
		uploadedByID:    make(map[string]uploadedRecord),
		updatedMetaByID: make(map[string]map[string]any),
		albums:          make(map[string]*mockAlbum),
	}
}

func (m *mockImmichServer) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "test-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/server/version":
			_ = json.NewEncoder(w).Encode(map[string]int{"major": 1, "minor": 135, "patch": 0})
		case r.Method == http.MethodGet && r.URL.Path == "/api/users/me":
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "u1", "name": "Test User", "email": "test@example.com"})
		case r.Method == http.MethodPost && r.URL.Path == "/api/assets/bulk-upload-check":
			var req struct {
				Assets []struct {
					ID       string `json:"id"`
					Checksum string `json:"checksum"`
				} `json:"assets"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			m.mu.Lock()
			results := make([]map[string]any, 0, len(req.Assets))
			for _, item := range req.Assets {
				if existingID, ok := m.existingByB64[item.Checksum]; ok {
					results = append(results, map[string]any{
						"id":      item.ID,
						"assetId": existingID,
						"action":  "reject",
						"reason":  "duplicate",
					})
				} else {
					results = append(results, map[string]any{
						"id":     item.ID,
						"action": "accept",
					})
				}
			}
			m.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"results": results})

		case r.Method == http.MethodPost && r.URL.Path == "/api/assets":
			_ = r.ParseMultipartForm(32 << 20)
			file, header, err := r.FormFile("assetData")
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			data, _ := io.ReadAll(file)
			_ = file.Close()

			checksum := r.Header.Get("x-immich-checksum")
			m.mu.Lock()
			m.mutationRequests++
			if existingID, ok := m.existingByB64[checksum]; ok {
				m.mu.Unlock()
				w.WriteHeader(http.StatusOK)
				_ = json.NewEncoder(w).Encode(map[string]any{"id": existingID, "status": "duplicate"})
				return
			}
			m.nextAssetSeq++
			id := fmt.Sprintf("immich-asset-%d", m.nextAssetSeq)
			m.existingByB64[checksum] = id
			m.uploadedByID[id] = uploadedRecord{
				Filename:         header.Filename,
				Checksum:         checksum,
				IsFavorite:       r.FormValue("isFavorite"),
				Visibility:       r.FormValue("visibility"),
				LivePhotoVideoID: r.FormValue("livePhotoVideoId"),
				Bytes:            data,
			}
			m.uploadOrder = append(m.uploadOrder, header.Filename)
			m.mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "status": "created"})

		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/assets/"):
			id := strings.TrimPrefix(r.URL.Path, "/api/assets/")
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			m.mu.Lock()
			m.mutationRequests++
			if m.updatedMetaByID[id] == nil {
				m.updatedMetaByID[id] = make(map[string]any)
			}
			for k, v := range body {
				m.updatedMetaByID[id][k] = v
			}
			m.mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id})

		case r.Method == http.MethodGet && r.URL.Path == "/api/albums":
			m.mu.Lock()
			out := make([]map[string]any, 0, len(m.albums))
			for _, al := range m.albums {
				out = append(out, map[string]any{
					"id":          al.ID,
					"albumName":   al.Name,
					"description": al.Description,
					"ownerId":     "u1",
					"assetCount":  len(al.AssetIDs),
				})
			}
			m.mu.Unlock()
			_ = json.NewEncoder(w).Encode(out)

		case r.Method == http.MethodPost && r.URL.Path == "/api/albums":
			var req struct {
				AlbumName   string   `json:"albumName"`
				Description string   `json:"description"`
				AssetIDs    []string `json:"assetIds"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			m.mu.Lock()
			m.mutationRequests++
			m.nextAlbumSeq++
			id := fmt.Sprintf("album-%d", m.nextAlbumSeq)
			m.albums[id] = &mockAlbum{
				ID:          id,
				Name:        req.AlbumName,
				Description: req.Description,
				AssetIDs:    append([]string(nil), req.AssetIDs...),
			}
			m.mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "albumName": req.AlbumName, "ownerId": "u1"})

		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/albums/") && strings.HasSuffix(r.URL.Path, "/assets"):
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/albums/"), "/assets")
			var req struct {
				IDs []string `json:"ids"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			m.mu.Lock()
			m.mutationRequests++
			results := make([]map[string]any, 0, len(req.IDs))
			if al, ok := m.albums[id]; ok {
				al.AssetIDs = append(al.AssetIDs, req.IDs...)
				for _, aid := range req.IDs {
					results = append(results, map[string]any{"id": aid, "success": true})
				}
			}
			m.mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(results)

		case r.Method == http.MethodPost && r.URL.Path == "/api/stacks":
			var req struct {
				AssetIDs []string `json:"assetIds"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			m.mu.Lock()
			m.mutationRequests++
			m.stacks = append(m.stacks, req.AssetIDs)
			m.mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "stack-1", "primaryAssetId": req.AssetIDs[0]})

		default:
			http.NotFound(w, r)
		}
	})
}

func sha1B64(data string) string {
	s := sha1.Sum([]byte(data))
	return base64.StdEncoding.EncodeToString(s[:])
}

func TestEndToEndMultiPartZipAndTgzImport(t *testing.T) {
	dir := t.TempDir()

	// Build a multi-part Takeout combining .tgz (with Live Photo HEIC appearing BEFORE its MP4!)
	// and .zip (with original + edited + an already-on-server photo + album copies).
	writeOrderedTgz(t, filepath.Join(dir, "takeout-001.tgz"), []tarItem{
		// Live Photo HEIC appears BEFORE its MP4 in the sequential .tgz stream!
		{"Takeout/Google Photos/Photos from 2023/live.HEIC", "live-heic-content"},
		{"Takeout/Google Photos/Photos from 2023/live.HEIC.supplemental-metadata.json", `{"title":"live.HEIC","photoTakenTime":{"timestamp":"1700000000"},"description":"Live moment"}`},
		{"Takeout/Google Photos/Photos from 2023/live.MP4", "live-mp4-content"},
		{"Takeout/Google Photos/Road Trip/metadata.json", `{"title":"Road Trip 2023","description":"Pacific Coast Highway"}`},
		{"Takeout/Google Photos/Road Trip/already_in_immich.jpg", "preexisting-photo-bytes"},
	})

	writeZipFixture(t, filepath.Join(dir, "takeout-002.zip"), map[string]string{
		"Takeout/Google Photos/Photos from 2023/mountain.jpg":                            "mountain-orig-bytes",
		"Takeout/Google Photos/Photos from 2023/mountain-edited.jpg":                     "mountain-edited-bytes",
		"Takeout/Google Photos/Photos from 2023/mountain.jpg.supplemental-metadata.json": `{"title":"mountain.jpg","description":"Alpine peak","photoTakenTime":{"timestamp":"1690000000"},"geoData":{"latitude":46.5,"longitude":7.9},"favorited":true,"archived":true}`,
		// Duplicate copy of mountain.jpg in Road Trip album across parts!
		"Takeout/Google Photos/Road Trip/mountain.jpg": "mountain-orig-bytes",
	})

	mock := newMockImmichServer()
	// Pre-seed already_in_immich.jpg on the server to verify bulk-upload-check skips re-uploading
	// while still adding it to the "Road Trip 2023" album!
	mock.existingByB64[sha1B64("preexisting-photo-bytes")] = "existing-server-id-99"

	srv := httptest.NewServer(mock.handler())
	defer srv.Close()

	client, err := immich.NewClient(immich.ClientOptions{
		BaseURL: srv.URL,
		APIKey:  "test-key",
	})
	if err != nil {
		t.Fatal(err)
	}

	sources, err := archive.Discover([]string{dir})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	defer func() {
		for _, s := range sources {
			_ = s.Close()
		}
	}()

	plan, err := takeout.Scan(context.Background(), sources, takeout.ScanOptions{}, nil)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}

	// First run dry-run: must make zero mutations while still detecting the server duplicate.
	dryReport, err := Run(context.Background(), client, sources, plan, Options{
		DryRun: true,
	})
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if mock.mutationRequests != 0 {
		t.Fatalf("dry-run made %d mutation requests", mock.mutationRequests)
	}
	if dryReport.ServerDuplicates != 1 {
		t.Fatalf("dry-run expected 1 server duplicate, got %d", dryReport.ServerDuplicates)
	}

	// Real import run with state checkpoint file.
	statePath := filepath.Join(dir, "state.json")
	report, err := Run(context.Background(), client, sources, plan, Options{
		Concurrency: 3,
		StateFile:   statePath,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	if report.Failed != 0 {
		t.Fatalf("expected 0 failures, got %d: %+v", report.Failed, report.Failures)
	}
	// Unique assets: live.HEIC, live.MP4, mountain.jpg, mountain-edited.jpg (4 uploaded) + already_in_immich.jpg (1 server duplicate)
	if report.Uploaded != 4 {
		t.Errorf("expected 4 uploaded, got %d", report.Uploaded)
	}
	if report.ServerDuplicates != 1 {
		t.Errorf("expected 1 server duplicate, got %d", report.ServerDuplicates)
	}
	if report.AlbumsCreated != 1 {
		t.Errorf("expected 1 album created, got %d", report.AlbumsCreated)
	}
	if report.StacksCreated != 1 {
		t.Errorf("expected 1 stack created, got %d", report.StacksCreated)
	}

	// Verify Live Photo linkage: live.HEIC must carry live.MP4's Immich ID either on upload
	// or via post-upload PUT /api/assets/{id} {livePhotoVideoId} (streaming without parked blobs).
	var liveVidID, liveImgID, mountainOrigID, mountainEditedID string
	for id, rec := range mock.uploadedByID {
		switch rec.Filename {
		case "live.MP4":
			liveVidID = id
		case "live.HEIC":
			liveImgID = id
		case "mountain.jpg":
			mountainOrigID = id
		case "mountain-edited.jpg":
			mountainEditedID = id
		}
	}
	if liveVidID == "" || liveImgID == "" {
		t.Fatalf("missing uploaded live photo assets: %+v", mock.uploadedByID)
	}
	linkedOnUpload := mock.uploadedByID[liveImgID].LivePhotoVideoID == liveVidID
	linkedViaPut := mock.updatedMetaByID[liveImgID]["livePhotoVideoId"] == liveVidID
	if !linkedOnUpload && !linkedViaPut {
		t.Errorf("live.HEIC was not linked to live.MP4 (%s): upload=%q put=%v",
			liveVidID, mock.uploadedByID[liveImgID].LivePhotoVideoID, mock.updatedMetaByID[liveImgID])
	}

	// Verify mountain.jpg favorite, archive visibility, sidecar metadata update,
	// and that dateTimeOriginal is NOT overwritten by default (preserving EXIF timezone).
	mtn := mock.uploadedByID[mountainOrigID]
	if mtn.IsFavorite != "true" || mtn.Visibility != "archive" {
		t.Errorf("mountain.jpg flags mismatch: %+v", mtn)
	}
	mtnMeta := mock.updatedMetaByID[mountainOrigID]
	if mtnMeta["description"] != "Alpine peak" || mtnMeta["latitude"] != 46.5 || mtnMeta["longitude"] != 7.9 {
		t.Errorf("mountain.jpg updated metadata mismatch: %+v", mtnMeta)
	}
	if _, hasDateOverride := mtnMeta["dateTimeOriginal"]; hasDateOverride {
		t.Errorf("mountain.jpg should NOT overwrite dateTimeOriginal when OverrideExifDate is false")
	}

	// Verify Road Trip 2023 album has BOTH mountain.jpg (newly uploaded) AND existing-server-id-99 (pre-existing)!
	if len(mock.albums) != 1 {
		t.Fatalf("expected 1 album, got %d", len(mock.albums))
	}
	for _, al := range mock.albums {
		if al.Name != "Road Trip 2023" || al.Description != "Pacific Coast Highway" {
			t.Errorf("unexpected album: %+v", al)
		}
		if len(al.AssetIDs) != 2 {
			t.Errorf("expected 2 assets in album, got %v", al.AssetIDs)
		}
	}

	// Verify stack has [mountainEditedID, mountainOrigID] (edited is primary cover).
	if len(mock.stacks) != 1 || mock.stacks[0][0] != mountainEditedID || mock.stacks[0][1] != mountainOrigID {
		t.Errorf("unexpected stacks: %+v (want [%s, %s])", mock.stacks, mountainEditedID, mountainOrigID)
	}

	// Re-run with state file: everything should be skipped via state file (0 new uploads)!
	report2, err := Run(context.Background(), client, sources, plan, Options{
		Concurrency: 2,
		ServerURL:   srv.URL + "/api",
		UserID:      "u1",
		StateFile:   statePath,
	})
	if err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if report2.Uploaded != 0 || report2.AlreadyImported != 5 {
		t.Errorf("second run expected Uploaded=0, AlreadyImported=5; got %+v", report2)
	}

	// Re-run with a DIFFERENT server URL against the same state file must be refused!
	_, err = Run(context.Background(), client, sources, plan, Options{
		ServerURL: "https://different-immich.example.com/api",
		UserID:    "u1",
		StateFile: statePath,
	})
	if err == nil {
		t.Fatalf("expected error when reusing state file against a different server URL")
	}
}

func TestStateStoreConcurrentSavesAreAtomic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	st, err := loadStateStore(path, "https://immich.example.com/api", "user-1")
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for g := range 16 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 25 {
				key := fmt.Sprintf("sha-%d-%d", id, i)
				if err := st.Set(key, fmt.Sprintf("asset-%d-%d", id, i), true); err != nil {
					t.Errorf("Set failed: %v", err)
				}
				if i%5 == 0 {
					if err := st.Save(); err != nil {
						t.Errorf("Save failed: %v", err)
					}
				}
			}
		}(g)
	}
	wg.Wait()
	if err := st.Save(); err != nil {
		t.Fatalf("final Save: %v", err)
	}

	reloaded, err := loadStateStore(path, "https://immich.example.com/api", "user-1")
	if err != nil {
		t.Fatalf("reload state file: %v", err)
	}
	if len(reloaded.entries) != 16*25 {
		t.Fatalf("expected %d entries, got %d", 16*25, len(reloaded.entries))
	}
}

type tarItem struct {
	name    string
	content string
}

func writeOrderedTgz(t *testing.T, path string, items []tarItem) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)
	for _, item := range items {
		err := tw.WriteHeader(&tar.Header{
			Name:    item.name,
			Mode:    0o644,
			Size:    int64(len(item.content)),
			ModTime: time.Date(2023, 6, 1, 0, 0, 0, 0, time.UTC),
		})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(tw, item.content)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
}

func writeZipFixture(t *testing.T, path string, files map[string]string) {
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
			Modified: time.Date(2023, 6, 1, 0, 0, 0, 0, time.UTC),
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
