package immich

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestNormalizeBaseURL(t *testing.T) {
	tests := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"http://localhost:2283", "http://localhost:2283/api", false},
		{"http://localhost:2283/", "http://localhost:2283/api", false},
		{"https://photos.example.com/api/", "https://photos.example.com/api", false},
		{"https://photos.example.com/immich", "https://photos.example.com/immich/api", false},
		{"ftp://invalid", "", true},
		{"", "", true},
	}
	for _, tc := range tests {
		got, err := NormalizeBaseURL(tc.in)
		if (err != nil) != tc.wantErr {
			t.Errorf("NormalizeBaseURL(%q) err=%v, wantErr=%v", tc.in, err, tc.wantErr)
			continue
		}
		if got != tc.want {
			t.Errorf("NormalizeBaseURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestClientUploadLegacyArchiveFallbackAndRetry(t *testing.T) {
	var attempts atomic.Int32
	var gotLegacyArchive atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "secret-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.URL.Path != "/api/assets" {
			http.NotFound(w, r)
			return
		}
		n := attempts.Add(1)
		if err := r.ParseMultipartForm(10 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		// Attempt 1: simulate transient 503.
		if n == 1 {
			http.Error(w, "server busy", http.StatusServiceUnavailable)
			return
		}
		// Attempt 2: simulate older Immich rejecting "visibility" field.
		if r.FormValue("visibility") != "" {
			http.Error(w, `{"message":"property visibility should not exist"}`, http.StatusBadRequest)
			return
		}
		if r.FormValue("isArchived") == "true" {
			gotLegacyArchive.Store(true)
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":     "asset-123",
			"status": "created",
		})
	}))
	defer srv.Close()

	client, err := NewClient(ClientOptions{
		BaseURL: srv.URL,
		APIKey:  "secret-key",
		Retries: 2,
	})
	if err != nil {
		t.Fatal(err)
	}

	resp, err := client.UploadAsset(context.Background(), UploadAssetRequest{
		DeviceAssetID:  "gphotos-1",
		DeviceID:       "test-device",
		Filename:       "archived.jpg",
		ContentType:    "image/jpeg",
		ChecksumBase64: "dGVzdA==",
		FileCreatedAt:  time.Now().UTC(),
		FileModifiedAt: time.Now().UTC(),
		IsArchived:     true,
	}, func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader([]byte("jpeg-payload"))), nil
	})
	if err != nil {
		t.Fatalf("UploadAsset failed: %v", err)
	}
	if resp.ID != "asset-123" || resp.IsDuplicate() {
		t.Fatalf("unexpected upload response: %+v", resp)
	}
	if !gotLegacyArchive.Load() {
		t.Errorf("expected client to fall back to isArchived=true")
	}
}

func TestClientRefusesRedirectsAndDoesNotLeakAPIKey(t *testing.T) {
	var leaked atomic.Bool
	otherHost := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "" {
			leaked.Store(true)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer otherHost.Close()

	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, otherHost.URL+"/api/server/ping", http.StatusMovedPermanently)
	}))
	defer redirectSrv.Close()

	client, err := NewClient(ClientOptions{
		BaseURL: redirectSrv.URL,
		APIKey:  "top-secret-key",
		Retries: 1,
	})
	if err != nil {
		t.Fatal(err)
	}

	err = client.Ping(context.Background())
	if err == nil {
		t.Fatal("expected redirect error, got nil")
	}
	if leaked.Load() {
		t.Fatal("x-api-key was leaked across redirect!")
	}
}

func TestClientFilenameEscapingAndVersionSelection(t *testing.T) {
	var gotFilename string
	var gotLegacyArchive string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseMultipartForm(10 << 20)
		_, hdr, err := r.FormFile("assetData")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		gotFilename = hdr.Filename
		gotLegacyArchive = r.FormValue("isArchived")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "a1", "status": "created"})
	}))
	defer srv.Close()

	client, err := NewClient(ClientOptions{
		BaseURL: srv.URL,
		APIKey:  "k",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Proactively pick legacy isArchived for Immich < v1.133.0.
	client.SetServerVersion(ServerVersion{Major: 1, Minor: 132, Patch: 3})

	wantName := `quote"and\slash.jpg`
	_, err = client.UploadAsset(context.Background(), UploadAssetRequest{
		DeviceAssetID:  "id1",
		DeviceID:       "dev",
		Filename:       wantName,
		ContentType:    "image/jpeg",
		FileCreatedAt:  time.Now().UTC(),
		FileModifiedAt: time.Now().UTC(),
		IsArchived:     true,
	}, func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader([]byte("x"))), nil
	})
	if err != nil {
		t.Fatalf("UploadAsset: %v", err)
	}
	if gotFilename != wantName {
		t.Errorf("filename = %q, want %q", gotFilename, wantName)
	}
	if gotLegacyArchive != "true" {
		t.Errorf("expected proactive isArchived=true for v1.132.3, got %q", gotLegacyArchive)
	}
}

func TestAddAssetsToAlbumChecksPerItemErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"id": "a1", "success": true},
			{"id": "a2", "success": false, "error": "duplicate"},
			{"id": "a3", "success": false, "error": "not_found"},
		})
	}))
	defer srv.Close()

	client, err := NewClient(ClientOptions{BaseURL: srv.URL, APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	err = client.AddAssetsToAlbum(context.Background(), "alb-1", []string{"a1", "a2", "a3"})
	if err == nil {
		t.Fatal("expected error for not_found asset in album response")
	}
}
