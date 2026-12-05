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

const inMemorySpoolLimit = 16 * 1024 * 1024 // 16 MiB

// Options controls Pass 2 import execution.
type Options struct {
	Concurrency            int
	DeviceID               string
	DryRun                 bool
	NoAlbums               bool
	NoStackEdited          bool
	SkipPreflight          bool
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
	AlreadyImported  int               `json:"alreadyImported"`
	Unsupported      int               `json:"unsupported"`
	MetadataUpdated  int               `json:"metadataUpdated"`
	AlbumsCreated    int               `json:"albumsCreated"`
	AlbumsUpdated    int               `json:"albumsUpdated"`
	StacksCreated    int               `json:"stacksCreated"`
	Failed           int               `json:"failed"`
	Failures         []FailureRecord   `json:"failures,omitempty"`
	DurationSeconds  float64           `json:"durationSeconds"`
}

type stateStore struct {
	mu      sync.Mutex
	path    string
	entries map[string]string // sha1Hex -> immichAssetID
	dirty   int
}

func loadStateStore(path string) (*stateStore, error) {
	st := &stateStore{
		path:    path,
		entries: make(map[string]string),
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
	if err := json.Unmarshal(raw, &st.entries); err != nil {
		return nil, fmt.Errorf("parse state file %q: %w", path, err)
	}
	return st, nil
}

func (s *stateStore) Get(sha1Hex string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, ok := s.entries[sha1Hex]
	return id, ok
}

func (s *stateStore) Set(sha1Hex, assetID string) {
	s.mu.Lock()
	s.entries[sha1Hex] = assetID
	s.dirty++
	shouldFlush := s.path != "" && s.dirty >= 50
	s.mu.Unlock()
	if shouldFlush {
		_ = s.Save()
	}
}

func (s *stateStore) Save() error {
	if s.path == "" {
		return nil
	}
	s.mu.Lock()
	snapshot := make(map[string]string, len(s.entries))
	for k, v := range s.entries {
		snapshot[k] = v
	}
	s.dirty = 0
	s.mu.Unlock()

	encoded, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, encoded, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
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

	// Read up to limit+1 bytes to decide between memory and temp file when sizeHint is large/unknown.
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
	logf := opts.Log
	if logf == nil {
		logf = func(string, ...any) {}
	}

	report := &Report{
		DryRun: opts.DryRun,
		Scan:   plan.Stats,
	}

	state, err := loadStateStore(opts.StateFile)
	if err != nil {
		return nil, err
	}
	defer func() {
		if !opts.DryRun {
			_ = state.Save()
		}
	}()

	srcByID := make(map[int]archive.Source, len(sources))
	for _, s := range sources {
		srcByID[s.ID()] = s
	}

	// Track resolved Immich asset IDs by SHA-1 hex across all stages.
	var (
		idMu             sync.RWMutex
		assetIDBySHA1    = make(map[string]string, len(plan.Assets))
		failMu           sync.Mutex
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

	setAssetID := func(sha1Hex, assetID string) {
		idMu.Lock()
		assetIDBySHA1[sha1Hex] = assetID
		idMu.Unlock()
		if !opts.DryRun {
			state.Set(sha1Hex, assetID)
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
		if existingID, ok := state.Get(asset.SHA1Hex); ok && existingID != "" {
			assetIDBySHA1[asset.SHA1Hex] = existingID
			report.AlreadyImported++
			if opts.UpdateExistingMetadata {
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
				default:
					// Duplicate already exists on server.
					report.ServerDuplicates++
					if res.AssetID != "" {
						setAssetID(a.SHA1Hex, res.AssetID)
					}
					if opts.UpdateExistingMetadata && res.AssetID != "" {
						existingToUpdate = append(existingToUpdate, a)
					}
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

	// Progress tracking for uploads.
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
			recordFailure("upload", asset.Filename, err)
			if opts.Progress != nil {
				opts.Progress(done, totalUploads, asset.Filename, "failed")
			}
			return
		}

		setAssetID(asset.SHA1Hex, resp.ID)
		status := "uploaded"
		if resp.IsDuplicate() {
			dupCount.Add(1)
			status = "duplicate"
		} else {
			uploadedCount.Add(1)
		}

		// Sync sidecar metadata (description, GPS, exact photoTakenTime) via PUT /api/assets/{id}.
		shouldUpdateMeta := !resp.IsDuplicate() || opts.UpdateExistingMetadata
		if shouldUpdateMeta && asset.MatchedSidecar {
			if updReq, needed := buildMetadataUpdate(asset, resp.IsDuplicate()); needed {
				if err := client.UpdateAsset(ctx, resp.ID, updReq); err != nil {
					recordFailure("metadata", asset.Filename, err)
				} else {
					metaUpdatedCount.Add(1)
				}
			}
		}

		if opts.Progress != nil {
			opts.Progress(done, totalUploads, asset.Filename, status)
		}
	}

	// Step 2: Partition pending assets so Live Photo videos always upload before their still images,
	// while .tgz archives are each streamed only ONCE.
	var (
		randomAccessVideos []*takeout.UniqueAsset
		randomAccessOther  []*takeout.UniqueAsset
		tgzBySource        = make(map[int]map[int]*takeout.UniqueAsset) // sourceID -> entryIndex -> asset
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

	// 2b. Stream each .tgz source once, handing spooled entries to a bounded concurrent worker pool.
	type deferredLivePhoto struct {
		asset *takeout.UniqueAsset
		blob  *spooledBlob
	}
	var deferred []*deferredLivePhoto
	defer func() {
		for _, d := range deferred {
			d.blob.Cleanup()
		}
	}()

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
			for idx := range wantedMap {
				wantedIdx[idx] = true
			}

			walkErr := tgzSrc.WalkSelected(ctx, wantedIdx, func(entry archive.Entry, r io.Reader) error {
				asset := wantedMap[entry.EntryIndex]
				blob, err := spoolReader(r, entry.Size)
				if err != nil {
					recordFailure("read", asset.Filename, err)
					return nil
				}

				// If this is a Live Photo still image whose companion video isn't uploaded yet,
				// park its spooled blob until all .tgz streams finish uploading companion videos.
				if asset.LivePhotoVideoSHA1 != "" {
					if _, ready := getAssetID(asset.LivePhotoVideoSHA1); !ready {
						deferred = append(deferred, &deferredLivePhoto{asset: asset, blob: blob})
						return nil
					}
				}

				select {
				case jobs <- tgzJob{asset: asset, blob: blob}:
					return nil
				case <-ctx.Done():
					blob.Cleanup()
					return ctx.Err()
				}
			})
			if walkErr != nil && !errors.Is(walkErr, context.Canceled) {
				recordFailure("archive", src.Path(), walkErr)
			}
		}

		close(jobs)
		wg.Wait()

		// Upload any deferred Live Photo stills from .tgz now that all companion videos are uploaded.
		if len(deferred) > 0 && ctx.Err() == nil {
			defJobs := make(chan *deferredLivePhoto)
			var defWG sync.WaitGroup
			workers := opts.Concurrency
			if workers > len(deferred) {
				workers = len(deferred)
			}
			for range workers {
				defWG.Add(1)
				go func() {
					defer defWG.Done()
					for d := range defJobs {
						uploadOne(d.asset, d.blob.Open)
						d.blob.Cleanup()
					}
				}()
			}
			for _, d := range deferred {
				if ctx.Err() != nil {
					break
				}
				defJobs <- d
			}
			close(defJobs)
			defWG.Wait()
		}
	}

	// 2c. Upload remaining random-access assets (including Live Photo stills now that all videos are uploaded).
	runRandomAccessBatch(randomAccessOther)

	report.Uploaded = int(uploadedCount.Load())
	report.ServerDuplicates += int(dupCount.Load())
	report.MetadataUpdated = int(metaUpdatedCount.Load())

	// Step 3: Optionally update metadata for assets that already existed on Immich.
	if opts.UpdateExistingMetadata && len(existingToUpdate) > 0 && ctx.Err() == nil {
		for _, asset := range existingToUpdate {
			if ctx.Err() != nil {
				break
			}
			assetID, ok := getAssetID(asset.SHA1Hex)
			if !ok || !asset.MatchedSidecar {
				continue
			}
			if updReq, needed := buildMetadataUpdate(asset, true); needed {
				if err := client.UpdateAsset(ctx, assetID, updReq); err != nil {
					recordFailure("metadata", asset.Filename, err)
				} else {
					report.MetadataUpdated++
				}
			}
		}
	}

	// Step 4: Create / update Immich albums.
	if !opts.NoAlbums && len(plan.Albums) > 0 && ctx.Err() == nil {
		existingAlbums, err := client.ListAlbums(ctx)
		if err != nil {
			recordFailure("albums", "list-albums", err)
		} else {
			albumByName := make(map[string]immich.Album, len(existingAlbums))
			for _, al := range existingAlbums {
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
						recordFailure("album", albumPlan.Name, err)
					} else {
						report.AlbumsUpdated++
					}
				} else {
					created, err := client.CreateAlbum(ctx, albumPlan.Name, albumPlan.Description, assetIDs)
					if err != nil {
						recordFailure("album", albumPlan.Name, err)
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
				recordFailure("stack", strings.Join(ids, ","), err)
			} else {
				report.StacksCreated++
			}
		}
	}

	report.DurationSeconds = time.Since(start).Seconds()
	return report, nil
}

func buildMetadataUpdate(asset *takeout.UniqueAsset, includeFlags bool) (immich.UpdateAssetRequest, bool) {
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
	if asset.HasSidecarTime {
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
