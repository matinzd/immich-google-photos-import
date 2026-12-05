package importer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/matinzd/immich-google-photos-import/internal/archive"
	"github.com/matinzd/immich-google-photos-import/internal/immich"
	"github.com/matinzd/immich-google-photos-import/internal/takeout"
)

const (
	inMemorySpoolLimit = 16 * 1024 * 1024 // 16 MiB
	stateFlushCount    = 500
	stateFlushInterval = 10 * time.Second
)

// Options controls Pass 2 import execution.
type Options struct {
	Concurrency            int
	DeviceID               string
	ServerURL              string
	UserID                 string
	DryRun                 bool
	NoAlbums               bool
	NoStackEdited          bool
	SkipPreflight          bool
	OverrideExifDate       bool
	UpdateExistingMetadata bool
	StateFile              string
	Verbose                bool
	Log                    func(format string, args ...any)
	Progress               func(done, total int, filename string, status string)
}

// FailureRecord records a single failed asset, metadata update, album, or stack operation.
type FailureRecord struct {
	Stage  string `json:"stage"`
	Target string `json:"target"`
	Error  string `json:"error"`
}

// Report summarizes the outcome of an import run.
type Report struct {
	DryRun           bool              `json:"dryRun"`
	Scan             takeout.ScanStats `json:"scan"`
	Uploaded         int               `json:"uploaded"`
	ServerDuplicates int               `json:"serverDuplicates"`
	ServerTrashed    int               `json:"serverTrashed"`
	AlreadyImported  int               `json:"alreadyImported"`
	Unsupported      int               `json:"unsupported"`
	MetadataUpdated  int               `json:"metadataUpdated"`
	LivePhotosLinked int               `json:"livePhotosLinked"`
	AlbumsCreated    int               `json:"albumsCreated"`
	AlbumsUpdated    int               `json:"albumsUpdated"`
	StacksCreated    int               `json:"stacksCreated"`
	Failed           int               `json:"failed"`
	Failures         []FailureRecord   `json:"failures,omitempty"`
	DurationSeconds  float64           `json:"durationSeconds"`
}

type stateAsset struct {
	AssetID        string `json:"assetId"`
	MetadataSynced bool   `json:"metadataSynced"`
}

type stateFilePayload struct {
	Version   int                   `json:"version"`
	ServerURL string                `json:"serverUrl,omitempty"`
	UserID    string                `json:"userId,omitempty"`
	Assets    map[string]stateAsset `json:"assets"`
}

type stateStore struct {
	mu        sync.Mutex
	saveMu    sync.Mutex
	path      string
	serverURL string
	userID    string
	entries   map[string]stateAsset
	dirty     int
	lastSave  time.Time
}

func loadStateStore(path, serverURL, userID string) (*stateStore, error) {
	st := &stateStore{
		path:      path,
		serverURL: strings.TrimRight(strings.TrimSpace(serverURL), "/"),
		userID:    strings.TrimSpace(userID),
		entries:   make(map[string]stateAsset),
		lastSave:  time.Now(),
	}
	if path == "" {
		return st, nil
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read state file %q: %w", path, err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return st, nil
	}

	var payload stateFilePayload
	if err := json.Unmarshal(raw, &payload); err == nil && payload.Version >= 1 && payload.Assets != nil {
		if st.serverURL != "" && payload.ServerURL != "" && !strings.EqualFold(strings.TrimRight(payload.ServerURL, "/"), st.serverURL) {
			return nil, fmt.Errorf("state file %q belongs to server %q, not %q (use a separate --state-file)", path, payload.ServerURL, st.serverURL)
		}
		if st.userID != "" && payload.UserID != "" && payload.UserID != st.userID {
			return nil, fmt.Errorf("state file %q belongs to user %q, not %q (use a separate --state-file)", path, payload.UserID, st.userID)
		}
		st.entries = payload.Assets
		if st.serverURL == "" {
			st.serverURL = payload.ServerURL
		}
		if st.userID == "" {
			st.userID = payload.UserID
		}
		return st, nil
	}

	// Backward compatibility: older flat map[sha1Hex]assetID format.
	var legacy map[string]string
	if err := json.Unmarshal(raw, &legacy); err != nil {
		return nil, fmt.Errorf("parse state file %q: %w", path, err)
	}
	for k, id := range legacy {
		st.entries[k] = stateAsset{AssetID: id, MetadataSynced: true}
	}
	return st, nil
}

func (s *stateStore) Get(sha1Hex string) (stateAsset, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[sha1Hex]
	return e, ok
}

func (s *stateStore) Set(sha1Hex, assetID string, metadataSynced bool) error {
	s.mu.Lock()
	prev := s.entries[sha1Hex]
	s.entries[sha1Hex] = stateAsset{
		AssetID:        assetID,
		MetadataSynced: metadataSynced || prev.MetadataSynced,
	}
	s.dirty++
	shouldFlush := s.path != "" && (s.dirty >= stateFlushCount || time.Since(s.lastSave) >= stateFlushInterval)
	s.mu.Unlock()
	if shouldFlush {
		return s.Save()
	}
	return nil
}

func (s *stateStore) Save() error {
	if s.path == "" {
		return nil
	}
	s.saveMu.Lock()
	defer s.saveMu.Unlock()

	s.mu.Lock()
	if s.dirty == 0 && len(s.entries) == 0 {
		s.mu.Unlock()
		return nil
	}
	snapshot := make(map[string]stateAsset, len(s.entries))
	for k, v := range s.entries {
		snapshot[k] = v
	}
	serverURL := s.serverURL
	userID := s.userID
	s.dirty = 0
	s.lastSave = time.Now()
	s.mu.Unlock()

	payload := stateFilePayload{
		Version:   1,
		ServerURL: serverURL,
		UserID:    userID,
		Assets:    snapshot,
	}
	encoded, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}

	dir := filepath.Dir(s.path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}

	tmp, err := os.CreateTemp(dir, ".immich-state-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp state file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanupTmp := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}

	if err := tmp.Chmod(0o600); err != nil {
		cleanupTmp()
		return err
	}
	if _, err := tmp.Write(encoded); err != nil {
		cleanupTmp()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanupTmp()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, s.path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

// spooledBlob holds an entry read from a sequential .tgz stream in memory (if small)
// or in a temporary file (if large), enabling concurrent uploads and safe retries.
type spooledBlob struct {
	mem     []byte
	tmpPath string
}

func spoolReader(r io.Reader, sizeHint int64) (*spooledBlob, error) {
	if sizeHint > 0 && sizeHint <= inMemorySpoolLimit {
		buf := make([]byte, 0, sizeHint)
		w := bytes.NewBuffer(buf)
		if _, err := io.Copy(w, r); err != nil {
			return nil, err
		}
		return &spooledBlob{mem: w.Bytes()}, nil
	}

	var memBuf bytes.Buffer
	n, err := io.Copy(&memBuf, io.LimitReader(r, inMemorySpoolLimit+1))
	if err != nil {
		return nil, err
	}
	if n <= inMemorySpoolLimit {
		return &spooledBlob{mem: memBuf.Bytes()}, nil
	}

	tmp, err := os.CreateTemp("", "immich-gphotos-spool-*")
	if err != nil {
		return nil, fmt.Errorf("create spool file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}

	if _, err := tmp.Write(memBuf.Bytes()); err != nil {
		cleanup()
		return nil, err
	}
	if _, err := io.Copy(tmp, r); err != nil {
		cleanup()
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return nil, err
	}
	return &spooledBlob{tmpPath: tmpPath}, nil
}

func (b *spooledBlob) Open() (io.ReadCloser, error) {
	if b.tmpPath != "" {
		return os.Open(b.tmpPath)
	}
	return io.NopCloser(bytes.NewReader(b.mem)), nil
}

func (b *spooledBlob) Cleanup() {
	if b.tmpPath != "" {
		_ = os.Remove(b.tmpPath)
		b.tmpPath = ""
	}
	b.mem = nil
}

// Run executes the resolved ImportPlan against Immich.
// In dry-run mode, client may be nil (no server check) or non-nil (runs read-only bulk-upload-check).
func Run(ctx context.Context, client *immich.Client, sources []archive.Source, plan *takeout.ImportPlan, opts Options) (*Report, error) {
	start := time.Now()
	if opts.Concurrency <= 0 {
		opts.Concurrency = 4
	}
	if opts.DeviceID == "" {
		opts.DeviceID = "google-photos-takeout"
	}
	serverURL := opts.ServerURL
	if serverURL == "" && client != nil {
		serverURL = client.BaseURL()
	}
	logf := opts.Log
	if logf == nil {
		logf = func(string, ...any) {}
	}

	report := &Report{
		DryRun: opts.DryRun,
		Scan:   plan.Stats,
	}

	// Propagate any non-fatal Pass 1 scan errors into the final report.
	for _, se := range plan.ScanErrors {
		report.Failures = append(report.Failures, FailureRecord{
			Stage:  "scan",
			Target: fmt.Sprintf("%s:%s", filepath.Base(se.SourcePath), se.EntryPath),
			Error:  se.Error,
		})
		report.Failed++
	}

	state, err := loadStateStore(opts.StateFile, serverURL, opts.UserID)
	if err != nil {
		return nil, err
	}

	srcByID := make(map[int]archive.Source, len(sources))
	for _, s := range sources {
		srcByID[s.ID()] = s
	}

	var (
		idMu             sync.RWMutex
		assetIDBySHA1    = make(map[string]string, len(plan.Assets))
		failMu           sync.Mutex
		linkMu           sync.Mutex
		pendingLiveLinks []string // photoSHA1s uploaded before their companion video had an Immich ID
		existingToUpdate []*takeout.UniqueAsset
		pendingAssets    []*takeout.UniqueAsset
	)

	recordFailure := func(stage, target string, err error) {
		failMu.Lock()
		report.Failures = append(report.Failures, FailureRecord{
			Stage:  stage,
			Target: target,
			Error:  err.Error(),
		})
		report.Failed++
		failMu.Unlock()
	}

	defer func() {
		if !opts.DryRun {
			if saveErr := state.Save(); saveErr != nil {
				recordFailure("state", opts.StateFile, saveErr)
			}
		}
	}()

	setAssetID := func(sha1Hex, assetID string, metadataSynced bool) {
		idMu.Lock()
		assetIDBySHA1[sha1Hex] = assetID
		idMu.Unlock()
		if !opts.DryRun {
			if saveErr := state.Set(sha1Hex, assetID, metadataSynced); saveErr != nil {
				recordFailure("state", opts.StateFile, saveErr)
			}
		}
	}

	getAssetID := func(sha1Hex string) (string, bool) {
		idMu.RLock()
		id, ok := assetIDBySHA1[sha1Hex]
		idMu.RUnlock()
		return id, ok
	}

	// Step 1: Check local state file and optional Immich preflight bulk-upload-check.
	var toPreflight []*takeout.UniqueAsset
	for _, asset := range plan.Assets {
		if stEntry, ok := state.Get(asset.SHA1Hex); ok && stEntry.AssetID != "" {
			assetIDBySHA1[asset.SHA1Hex] = stEntry.AssetID
			report.AlreadyImported++
			if opts.UpdateExistingMetadata || (!stEntry.MetadataSynced && asset.MatchedSidecar) {
				existingToUpdate = append(existingToUpdate, asset)
			}
			continue
		}
		toPreflight = append(toPreflight, asset)
	}

	if client != nil && !opts.SkipPreflight && len(toPreflight) > 0 {
		items := make([]immich.BulkCheckItem, 0, len(toPreflight))
		for _, a := range toPreflight {
			items = append(items, immich.BulkCheckItem{
				ID:       a.SHA1Hex,
				Checksum: a.SHA1Base64,
			})
		}
		checkRes, err := client.BulkUploadCheck(ctx, items)
		if err != nil {
			return nil, fmt.Errorf("preflight bulk-upload-check: %w", err)
		}
		for _, a := range toPreflight {
			res, found := checkRes[a.SHA1Hex]
			if found && strings.EqualFold(res.Action, "reject") {
				switch strings.ToLower(res.Reason) {
				case "unsupported-format":
					report.Unsupported++
					if opts.Verbose {
						logf("skipping unsupported format: %s", a.Filename)
					}
					continue
				case "duplicate":
					if res.IsTrashed {
						report.ServerTrashed++
						logf("warning: %s already exists in Immich Trash (assetId=%s); skipping album assignment", a.Filename, res.AssetID)
						continue
					}
					if res.AssetID == "" {
						recordFailure("preflight", a.Filename, fmt.Errorf("server rejected as duplicate without returning assetId"))
						continue
					}
					report.ServerDuplicates++
					setAssetID(a.SHA1Hex, res.AssetID, !opts.UpdateExistingMetadata)
					if opts.UpdateExistingMetadata {
						existingToUpdate = append(existingToUpdate, a)
					}
					continue
				default:
					recordFailure("preflight", a.Filename, fmt.Errorf("server rejected asset (reason=%q)", res.Reason))
					continue
				}
			}
			pendingAssets = append(pendingAssets, a)
		}
	} else {
		pendingAssets = toPreflight
	}

	if opts.DryRun {
		report.DurationSeconds = time.Since(start).Seconds()
		return report, nil
	}

	if client == nil {
		return nil, fmt.Errorf("immich client is required when not in dry-run mode")
	}

	totalUploads := len(pendingAssets)
	var doneUploads atomic.Int64
	var uploadedCount atomic.Int64
	var dupCount atomic.Int64
	var metaUpdatedCount atomic.Int64

	uploadOne := func(asset *takeout.UniqueAsset, openData func() (io.ReadCloser, error)) {
		if ctx.Err() != nil {
			return
		}
		liveVidID := ""
		if asset.LivePhotoVideoSHA1 != "" {
			if id, ok := getAssetID(asset.LivePhotoVideoSHA1); ok {
				liveVidID = id
			}
		}

		req := immich.UploadAssetRequest{
			DeviceAssetID:    fmt.Sprintf("gphotos-%s", asset.SHA1Hex[:16]),
			DeviceID:         opts.DeviceID,
			Filename:         asset.Filename,
			ContentType:      takeout.MimeTypeForFilename(asset.Filename),
			ChecksumBase64:   asset.SHA1Base64,
			FileCreatedAt:    asset.TakenAt,
			FileModifiedAt:   asset.ModifiedAt,
			IsFavorite:       asset.IsFavorite,
			IsArchived:       asset.IsArchived,
			LivePhotoVideoID: liveVidID,
		}

		resp, err := client.UploadAsset(ctx, req, openData)
		done := int(doneUploads.Add(1))
		if err != nil {
			// Do not pollute failure list with in-flight cancellations caused by Ctrl-C.
			if ctx.Err() != nil {
				return
			}
			recordFailure("upload", asset.Filename, err)
			if opts.Progress != nil {
				opts.Progress(done, totalUploads, asset.Filename, "failed")
			}
			return
		}

		status := "uploaded"
		if resp.IsDuplicate() {
			dupCount.Add(1)
			status = "duplicate"
		} else {
			uploadedCount.Add(1)
		}

		// If this Live Photo still uploaded before its companion video (e.g. in a .tgz stream),
		// queue it for post-upload linking via PUT /api/assets/{id} {livePhotoVideoId}.
		if asset.LivePhotoVideoSHA1 != "" && liveVidID == "" {
			linkMu.Lock()
			pendingLiveLinks = append(pendingLiveLinks, asset.SHA1Hex)
			linkMu.Unlock()
		}

		// Sync sidecar metadata (description, GPS, optional EXIF date override) via PUT /api/assets/{id}.
		shouldUpdateMeta := !resp.IsDuplicate() || opts.UpdateExistingMetadata
		metaSynced := true
		if shouldUpdateMeta && asset.MatchedSidecar {
			if updReq, needed := buildMetadataUpdate(asset, resp.IsDuplicate(), opts.OverrideExifDate); needed {
				// Record asset ID before metadata update (with metadataSynced=false) so a crash doesn't re-upload,
				// then mark metadataSynced=true once PUT succeeds.
				setAssetID(asset.SHA1Hex, resp.ID, false)
				if err := client.UpdateAsset(ctx, resp.ID, updReq); err != nil {
					metaSynced = false
					if ctx.Err() == nil {
						recordFailure("metadata", asset.Filename, err)
					}
				} else {
					metaUpdatedCount.Add(1)
				}
			}
		}
		if metaSynced {
			setAssetID(asset.SHA1Hex, resp.ID, true)
		}

		if opts.Progress != nil {
			opts.Progress(done, totalUploads, asset.Filename, status)
		}
	}

	// Step 2: Partition pending assets between random-access sources (.zip/dir) and sequential (.tgz) sources.
	var (
		randomAccessVideos []*takeout.UniqueAsset
		randomAccessOther  []*takeout.UniqueAsset
		tgzBySource        = make(map[int]map[int]*takeout.UniqueAsset)
	)

	for _, asset := range pendingAssets {
		src := srcByID[asset.PrimaryEntry.SourceID]
		if src == nil {
			recordFailure("upload", asset.Filename, fmt.Errorf("missing source %d", asset.PrimaryEntry.SourceID))
			continue
		}
		if src.SupportsRandomAccess() {
			if asset.IsLivePhotoVideo {
				randomAccessVideos = append(randomAccessVideos, asset)
			} else {
				randomAccessOther = append(randomAccessOther, asset)
			}
		} else {
			m := tgzBySource[src.ID()]
			if m == nil {
				m = make(map[int]*takeout.UniqueAsset)
				tgzBySource[src.ID()] = m
			}
			m[asset.PrimaryEntry.EntryIndex] = asset
		}
	}

	runRandomAccessBatch := func(batch []*takeout.UniqueAsset) {
		if len(batch) == 0 {
			return
		}
		jobs := make(chan *takeout.UniqueAsset)
		var wg sync.WaitGroup
		workers := opts.Concurrency
		if workers > len(batch) {
			workers = len(batch)
		}
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for asset := range jobs {
					src := srcByID[asset.PrimaryEntry.SourceID]
					entry := asset.PrimaryEntry
					uploadOne(asset, func() (io.ReadCloser, error) {
						return src.Open(entry)
					})
				}
			}()
		}
		for _, a := range batch {
			if ctx.Err() != nil {
				break
			}
			jobs <- a
		}
		close(jobs)
		wg.Wait()
	}

	// 2a. Upload Live Photo companion videos from random-access sources first.
	runRandomAccessBatch(randomAccessVideos)

	// 2b. Stream each .tgz source once with strictly bounded in-flight spooling (no parked blobs!).
	if len(tgzBySource) > 0 && ctx.Err() == nil {
		type tgzJob struct {
			asset *takeout.UniqueAsset
			blob  *spooledBlob
		}
		jobs := make(chan tgzJob, opts.Concurrency)
		var wg sync.WaitGroup
		for range opts.Concurrency {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := range jobs {
					uploadOne(j.asset, j.blob.Open)
					j.blob.Cleanup()
				}
			}()
		}

		for _, src := range sources {
			if ctx.Err() != nil {
				break
			}
			wantedMap, ok := tgzBySource[src.ID()]
			if !ok || len(wantedMap) == 0 {
				continue
			}
			tgzSrc, ok := src.(*archive.TgzSource)
			if !ok {
				continue
			}
			wantedIdx := make(map[int]bool, len(wantedMap))
			seenIdx := make(map[int]bool, len(wantedMap))
			for idx := range wantedMap {
				wantedIdx[idx] = true
			}

			walkErr := tgzSrc.WalkSelected(ctx, wantedIdx, func(entry archive.Entry, r io.Reader) error {
				seenIdx[entry.EntryIndex] = true
				asset := wantedMap[entry.EntryIndex]
				blob, err := spoolReader(r, entry.Size)
				if err != nil {
					if ctx.Err() == nil {
						recordFailure("read", asset.Filename, err)
					}
					return nil
				}
				select {
				case jobs <- tgzJob{asset: asset, blob: blob}:
					return nil
				case <-ctx.Done():
					blob.Cleanup()
					return ctx.Err()
				}
			})
			if walkErr != nil && ctx.Err() == nil {
				recordFailure("archive", src.Path(), walkErr)
				for idx, asset := range wantedMap {
					if !seenIdx[idx] {
						recordFailure("upload", asset.Filename, fmt.Errorf("not reached due to archive error in %s: %w", filepath.Base(src.Path()), walkErr))
					}
				}
			}
		}

		close(jobs)
		wg.Wait()
	}

	// 2c. Upload remaining random-access assets (now all .zip and .tgz Live Photo videos are uploaded).
	runRandomAccessBatch(randomAccessOther)

	report.Uploaded = int(uploadedCount.Load())
	report.ServerDuplicates += int(dupCount.Load())
	report.MetadataUpdated = int(metaUpdatedCount.Load())

	// Step 3a: Link any Live Photo stills that were uploaded before their companion video (via PUT /api/assets/{id}).
	if len(pendingLiveLinks) > 0 && ctx.Err() == nil {
		for _, photoSHA := range pendingLiveLinks {
			if ctx.Err() != nil {
				break
			}
			asset := plan.BySHA1[photoSHA]
			if asset == nil || asset.LivePhotoVideoSHA1 == "" {
				continue
			}
			photoID, okP := getAssetID(photoSHA)
			videoID, okV := getAssetID(asset.LivePhotoVideoSHA1)
			if !okP || !okV || photoID == "" || videoID == "" {
				continue
			}
			vid := videoID
			if err := client.UpdateAsset(ctx, photoID, immich.UpdateAssetRequest{LivePhotoVideoID: &vid}); err != nil {
				if ctx.Err() == nil {
					recordFailure("live-photo", asset.Filename, err)
				}
			} else {
				report.LivePhotosLinked++
			}
		}
	}

	// Step 3b: Update metadata for existing assets (when --update-existing-metadata or retrying an interrupted metadata PUT).
	if len(existingToUpdate) > 0 && ctx.Err() == nil {
		for _, asset := range existingToUpdate {
			if ctx.Err() != nil {
				break
			}
			assetID, ok := getAssetID(asset.SHA1Hex)
			if !ok || !asset.MatchedSidecar {
				continue
			}
			if updReq, needed := buildMetadataUpdate(asset, opts.UpdateExistingMetadata, opts.OverrideExifDate); needed {
				if err := client.UpdateAsset(ctx, assetID, updReq); err != nil {
					if ctx.Err() == nil {
						recordFailure("metadata", asset.Filename, err)
					}
				} else {
					report.MetadataUpdated++
					setAssetID(asset.SHA1Hex, assetID, true)
				}
			} else {
				setAssetID(asset.SHA1Hex, assetID, true)
			}
		}
	}

	// Step 4: Create / update Immich albums (matching only the authenticated user's own albums).
	if !opts.NoAlbums && len(plan.Albums) > 0 && ctx.Err() == nil {
		existingAlbums, err := client.ListAlbums(ctx)
		if err != nil {
			if ctx.Err() == nil {
				recordFailure("albums", "list-albums", err)
			}
		} else {
			albumByName := make(map[string]immich.Album, len(existingAlbums))
			for _, al := range existingAlbums {
				if opts.UserID != "" && al.OwnerID != "" && al.OwnerID != opts.UserID {
					continue
				}
				albumByName[al.AlbumName] = al
			}
			for _, albumPlan := range plan.Albums {
				if ctx.Err() != nil {
					break
				}
				assetIDs := make([]string, 0, len(albumPlan.AssetSHA1s))
				seenID := make(map[string]bool, len(albumPlan.AssetSHA1s))
				for _, sha := range albumPlan.AssetSHA1s {
					if id, ok := getAssetID(sha); ok && id != "" && !seenID[id] {
						seenID[id] = true
						assetIDs = append(assetIDs, id)
					}
				}
				if len(assetIDs) == 0 {
					continue
				}

				if existing, ok := albumByName[albumPlan.Name]; ok {
					if err := client.AddAssetsToAlbum(ctx, existing.ID, assetIDs); err != nil {
						if ctx.Err() == nil {
							recordFailure("album", albumPlan.Name, err)
						}
					} else {
						report.AlbumsUpdated++
					}
				} else {
					created, err := client.CreateAlbum(ctx, albumPlan.Name, albumPlan.Description, assetIDs)
					if err != nil {
						if ctx.Err() == nil {
							recordFailure("album", albumPlan.Name, err)
						}
					} else {
						albumByName[created.AlbumName] = created
						report.AlbumsCreated++
					}
				}
			}
		}
	}

	// Step 5: Stack -edited photos with their originals.
	if !opts.NoStackEdited && len(plan.Stacks) > 0 && ctx.Err() == nil {
		for _, stackPlan := range plan.Stacks {
			if ctx.Err() != nil {
				break
			}
			ids := make([]string, 0, len(stackPlan.AssetSHA1s))
			seenID := make(map[string]bool)
			for _, sha := range stackPlan.AssetSHA1s {
				if id, ok := getAssetID(sha); ok && id != "" && !seenID[id] {
					seenID[id] = true
					ids = append(ids, id)
				}
			}
			if len(ids) < 2 {
				continue
			}
			if _, err := client.CreateStack(ctx, ids); err != nil {
				if ctx.Err() == nil {
					recordFailure("stack", strings.Join(ids, ","), err)
				}
			} else {
				report.StacksCreated++
			}
		}
	}

	report.DurationSeconds = time.Since(start).Seconds()
	return report, nil
}

func buildMetadataUpdate(asset *takeout.UniqueAsset, includeFlags bool, overrideExifDate bool) (immich.UpdateAssetRequest, bool) {
	var req immich.UpdateAssetRequest
	needed := false

	if asset.Description != "" {
		desc := asset.Description
		req.Description = &desc
		needed = true
	}
	if asset.HasGeo {
		lat := asset.Latitude
		lon := asset.Longitude
		req.Latitude = &lat
		req.Longitude = &lon
		needed = true
	}
	if overrideExifDate && asset.HasSidecarTime {
		dt := asset.TakenAt.UTC().Format(time.RFC3339)
		req.DateTimeOriginal = &dt
		needed = true
	}
	if includeFlags {
		if asset.IsFavorite {
			fav := true
			req.IsFavorite = &fav
			needed = true
		}
		if asset.IsArchived {
			arch := true
			req.IsArchived = &arch
			needed = true
		}
	}

	return req, needed
}
