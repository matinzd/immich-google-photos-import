package takeout

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/matinzd/immich-google-photos-import/internal/archive"
)

// mediaOccurrence represents one media file found in one folder of one archive part.
type mediaOccurrence struct {
	entry           archive.Entry
	product         string
	confirmedPhotos bool
	folder          string
	filename        string
	sha1Hex         string
	sha1Base64      string
	sidecar         *SidecarJSON
}

// ProgressFunc is called periodically during Pass 1 scanning.
type ProgressFunc func(sourceIdx, totalSources int, sourcePath string, entriesScanned int)

// Scan performs Pass 1 across all Takeout sources (potentially spanning multiple .zip/.tgz parts),
// reads all JSON sidecars and album metadata, hashes media files for exact deduplication,
// resolves sidecars, albums, Live Photo pairs, and -edited photo stacks.
func Scan(ctx context.Context, sources []archive.Source, opts ScanOptions, progress ProgressFunc) (*ImportPlan, error) {
	// Keyed by product ("" for confirmed Photos root, or unknown product name pending structural verification).
	sidecarsByProdDir := make(map[string]map[string]*DirSidecarIndex)
	albumMetaByProdDir := make(map[string]map[string]AlbumMetadataJSON)
	productLooksLikePhotos := make(map[string]bool)
	productLooksLikePhotos[""] = true

	var rawOccurrences []*mediaOccurrence
	var scanErrors []ScanError

	stats := ScanStats{
		SourceCount: len(sources),
	}

	recordScanError := func(srcPath, entryPath string, err error) {
		scanErrors = append(scanErrors, ScanError{
			SourcePath: srcPath,
			EntryPath:  entryPath,
			Error:      err.Error(),
		})
		stats.ScanErrors++
	}

	addSidecar := func(prod, folder, filename string, sc SidecarJSON) {
		byDir := sidecarsByProdDir[prod]
		if byDir == nil {
			byDir = make(map[string]*DirSidecarIndex)
			sidecarsByProdDir[prod] = byDir
		}
		idx := byDir[folder]
		if idx == nil {
			idx = NewDirSidecarIndex()
			byDir[folder] = idx
		}
		idx.Add(filename, sc)
	}

	addAlbumMeta := func(prod, folder string, am AlbumMetadataJSON) {
		byDir := albumMetaByProdDir[prod]
		if byDir == nil {
			byDir = make(map[string]AlbumMetadataJSON)
			albumMetaByProdDir[prod] = byDir
		}
		byDir[folder] = am
	}

	for sIdx, src := range sources {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entriesInSrc := 0
		err := src.Walk(ctx, func(entry archive.Entry, open func() (io.ReadCloser, error)) error {
			stats.TotalEntries++
			entriesInSrc++
			if progress != nil && entriesInSrc%500 == 0 {
				progress(sIdx, len(sources), src.Path(), entriesInSrc)
			}

			if ShouldIgnorePath(entry.RawPath) {
				return nil
			}
			parsed, ok := parseTakeoutPath(entry.RawPath)
			if !ok {
				return nil
			}
			prod := parsed.Product
			if parsed.ConfirmedPhotos {
				prod = ""
			}
			folder := parsed.Folder
			filename := parsed.Filename

			if prod != "" && (isYearFolderName(folder) || isDateOnlyFolderName(folder)) {
				productLooksLikePhotos[prod] = true
			}

			lowerName := strings.ToLower(filename)

			// Handle JSON metadata files (sidecars and album metadata JSON, including localized names).
			if strings.HasSuffix(lowerName, ".json") {
				if entry.Size == 0 || entry.Size > 16*1024*1024 {
					return nil
				}
				rc, err := open()
				if err != nil {
					recordScanError(src.Path(), entry.RawPath, fmt.Errorf("open json: %w", err))
					return nil
				}
				raw, readErr := readAllWithContext(ctx, rc)
				_ = rc.Close()
				if readErr != nil {
					if errors.Is(readErr, context.Canceled) || errors.Is(readErr, context.DeadlineExceeded) {
						return readErr
					}
					recordScanError(src.Path(), entry.RawPath, fmt.Errorf("read json: %w", readErr))
					return nil
				}

				if am, isAlbum := parseAlbumMetadataJSON(lowerName, folder, raw); isAlbum {
					addAlbumMeta(prod, folder, am)
					if prod != "" {
						productLooksLikePhotos[prod] = true
					}
					return nil
				}

				var sc SidecarJSON
				if json.Unmarshal(raw, &sc) == nil && sc.IsItemSidecar() {
					addSidecar(prod, folder, filename, sc)
					if prod != "" {
						productLooksLikePhotos[prod] = true
					}
				}
				return nil
			}

			// Handle media files.
			if !IsMediaFilename(filename) || entry.Size <= 0 {
				return nil
			}

			rc, err := open()
			if err != nil {
				recordScanError(src.Path(), entry.RawPath, fmt.Errorf("open media: %w", err))
				return nil
			}
			h := sha1.New()
			n, copyErr := copyWithContext(ctx, h, rc)
			_ = rc.Close()
			if copyErr != nil {
				if errors.Is(copyErr, context.Canceled) || errors.Is(copyErr, context.DeadlineExceeded) {
					return copyErr
				}
				recordScanError(src.Path(), entry.RawPath, fmt.Errorf("hash media: %w", copyErr))
				return nil
			}
			if n == 0 {
				return nil
			}
			sum := h.Sum(nil)
			entry.Size = n

			rawOccurrences = append(rawOccurrences, &mediaOccurrence{
				entry:           entry,
				product:         prod,
				confirmedPhotos: parsed.ConfirmedPhotos,
				folder:          folder,
				filename:        filename,
				sha1Hex:         hex.EncodeToString(sum),
				sha1Base64:      base64.StdEncoding.EncodeToString(sum),
			})
			return nil
		})
		if err != nil {
			return nil, err
		}
		if progress != nil {
			progress(sIdx, len(sources), src.Path(), entriesInSrc)
		}
	}

	// Merge all confirmed and structurally-verified Google Photos product roots into unified dir maps.
	sidecarsByDir := make(map[string]*DirSidecarIndex)
	albumMetaByDir := make(map[string]AlbumMetadataJSON)

	for prod, looksLike := range productLooksLikePhotos {
		if !looksLike {
			continue
		}
		for dir, idx := range sidecarsByProdDir[prod] {
			dst := sidecarsByDir[dir]
			if dst == nil {
				dst = NewDirSidecarIndex()
				sidecarsByDir[dir] = dst
			}
			for _, rec := range idx.records {
				dst.Add(rec.Filename, rec.Data)
			}
		}
		for dir, am := range albumMetaByProdDir[prod] {
			albumMetaByDir[dir] = am
		}
	}

	// Filter occurrences to confirmed/detected Google Photos products.
	occurrences := make([]*mediaOccurrence, 0, len(rawOccurrences))
	for _, occ := range rawOccurrences {
		if occ.confirmedPhotos || productLooksLikePhotos[occ.product] {
			occurrences = append(occurrences, occ)
		}
	}
	stats.TotalMediaEntries = len(occurrences)

	// Step 2: Match sidecars for every media occurrence across all parts (by directory).
	occsByDir := make(map[string][]*mediaOccurrence)
	for _, occ := range occurrences {
		occsByDir[occ.folder] = append(occsByDir[occ.folder], occ)
		if idx := sidecarsByDir[occ.folder]; idx != nil {
			if sc, ok := idx.Match(occ.filename); ok {
				occ.sidecar = sc
			}
		}
	}

	// Sort directory names and per-directory occurrences for 100% deterministic pairing.
	dirNames := make([]string, 0, len(occsByDir))
	for dir := range occsByDir {
		dirNames = append(dirNames, dir)
	}
	sort.Strings(dirNames)

	livePhotoLinks := make(map[string]string) // photoSHA1 -> videoSHA1
	editedLinks := make(map[string]string)    // editedSHA1 -> originalSHA1

	for _, dir := range dirNames {
		dirOccs := occsByDir[dir]
		sort.Slice(dirOccs, func(i, j int) bool {
			li, lj := strings.ToLower(dirOccs[i].filename), strings.ToLower(dirOccs[j].filename)
			if li != lj {
				return li < lj
			}
			return dirOccs[i].sha1Hex < dirOccs[j].sha1Hex
		})

		imagesByStem := make(map[string]*mediaOccurrence)
		liveStillsByStem := make(map[string]*mediaOccurrence)
		liveVideosByStem := make(map[string]*mediaOccurrence)
		byLowerName := make(map[string]*mediaOccurrence)

		for _, occ := range dirOccs {
			lower := strings.ToLower(occ.filename)
			if _, exists := byLowerName[lower]; !exists {
				byLowerName[lower] = occ
			}
			ext := strings.ToLower(path.Ext(lower))
			stem := strings.TrimSuffix(lower, ext)
			if IsImageExt(ext) {
				if _, exists := imagesByStem[stem]; !exists {
					imagesByStem[stem] = occ
				}
				if IsLivePhotoStillExt(ext) {
					if _, exists := liveStillsByStem[stem]; !exists {
						liveStillsByStem[stem] = occ
					}
				}
			} else if IsLivePhotoVideoExt(ext) && occ.entry.Size <= MaxLivePhotoVideoBytes {
				if _, exists := liveVideosByStem[stem]; !exists {
					liveVideosByStem[stem] = occ
				}
			}
		}

		// Pair Live Photos deterministically (HEIC/HEIF/JPG + MOV/MP4 <= 25 MiB with identical stem in same directory).
		stillStems := make([]string, 0, len(liveStillsByStem))
		for stem := range liveStillsByStem {
			stillStems = append(stillStems, stem)
		}
		sort.Strings(stillStems)

		for _, stem := range stillStems {
			imgOcc := liveStillsByStem[stem]
			vidOcc, ok := liveVideosByStem[stem]
			if !ok || imgOcc.sha1Hex == vidOcc.sha1Hex {
				continue
			}
			if vidOcc.sidecar == nil && imgOcc.sidecar != nil {
				vidOcc.sidecar = imgOcc.sidecar
			} else if imgOcc.sidecar == nil && vidOcc.sidecar != nil {
				imgOcc.sidecar = vidOcc.sidecar
			}
			if _, exists := livePhotoLinks[imgOcc.sha1Hex]; !exists {
				livePhotoLinks[imgOcc.sha1Hex] = vidOcc.sha1Hex
			}
		}

		// Pair -edited images with their originals for stacking.
		if !opts.NoStackEdited {
			for _, occ := range dirOccs {
				if !IsImageExt(path.Ext(occ.filename)) {
					continue
				}
				origName, isEdited := StripEditedSuffix(occ.filename)
				if !isEdited {
					continue
				}
				origOcc := byLowerName[strings.ToLower(origName)]
				if origOcc == nil {
					origStem := strings.ToLower(strings.TrimSuffix(origName, path.Ext(origName)))
					origOcc = imagesByStem[origStem]
				}
				if origOcc != nil && origOcc.sha1Hex != occ.sha1Hex {
					if occ.sidecar == nil && origOcc.sidecar != nil {
						occ.sidecar = origOcc.sidecar
					}
					if _, exists := editedLinks[occ.sha1Hex]; !exists {
						editedLinks[occ.sha1Hex] = origOcc.sha1Hex
					}
				}
			}
		}
	}

	// Step 3: Deduplicate media occurrences by SHA-1 and merge metadata + album memberships.
	bySHA1 := make(map[string]*UniqueAsset)
	albumSetBySHA1 := make(map[string]map[string]bool)
	albumDescByName := make(map[string]string)

	for _, occ := range occurrences {
		asset, exists := bySHA1[occ.sha1Hex]
		if !exists {
			asset = &UniqueAsset{
				SHA1Hex:      occ.sha1Hex,
				SHA1Base64:   occ.sha1Base64,
				PrimaryEntry: occ.entry,
				Filename:     occ.filename,
				Size:         occ.entry.Size,
				TakenAt:      fallbackTime(occ.entry.ModTime),
				ModifiedAt:   fallbackTime(occ.entry.ModTime),
			}
			bySHA1[occ.sha1Hex] = asset
			albumSetBySHA1[occ.sha1Hex] = make(map[string]bool)
		} else {
			// Prefer random-access sources (zip/dir) over sequential .tgz when the same file exists in both.
			if asset.PrimaryEntry.Kind == archive.KindTgz && occ.entry.Kind != archive.KindTgz {
				asset.PrimaryEntry = occ.entry
			}
		}
		asset.CopyCount++

		// Folder-level Trash / Archive flags apply ONLY when the folder is NOT a user album with metadata.json.
		_, hasAlbumMeta := albumMetaByDir[occ.folder]
		if !hasAlbumMeta {
			if isTrashFolderName(occ.folder) {
				asset.IsTrashed = true
			}
			if isArchiveFolderName(occ.folder) {
				asset.IsArchived = true
			}
		}

		// Determine if this folder represents a user album.
		if !opts.NoAlbums {
			if albumName, albumDesc, isAlbum := resolveAlbumForFolder(occ.folder, albumMetaByDir, opts); isAlbum {
				albumSetBySHA1[occ.sha1Hex][albumName] = true
				if albumDesc != "" && albumDescByName[albumName] == "" {
					albumDescByName[albumName] = albumDesc
				}
			}
		}

		// Merge sidecar metadata.
		if occ.sidecar != nil {
			sc := occ.sidecar
			asset.MatchedSidecar = true
			if sc.Favorited {
				asset.IsFavorite = true
			}
			if sc.Archived {
				asset.IsArchived = true
			}
			if sc.Trashed {
				asset.IsTrashed = true
			}
			if sc.Description != "" && len(sc.Description) > len(asset.Description) {
				asset.Description = sc.Description
			}
			if t, ok := sc.BestTime(); ok {
				if !asset.HasSidecarTime || t.Before(asset.TakenAt) {
					asset.TakenAt = t
					asset.HasSidecarTime = true
				}
			}
			if geo, ok := sc.BestGeo(); ok && !asset.HasGeo {
				asset.HasGeo = true
				asset.Latitude = geo.Latitude
				asset.Longitude = geo.Longitude
			}
			if sc.Title != "" && len(sc.Title) > len(asset.Filename) {
				if strings.EqualFold(path.Ext(sc.Title), path.Ext(asset.Filename)) {
					if _, isEd := StripEditedSuffix(asset.Filename); !isEd {
						asset.Filename = sanitizeDisplayFilename(sc.Title)
					}
				}
			}
		}
	}

	// Step 4: Filter skipped items (trashed / archived) and build final asset list.
	filteredBySHA1 := make(map[string]*UniqueAsset, len(bySHA1))
	assets := make([]*UniqueAsset, 0, len(bySHA1))

	for sha, asset := range bySHA1 {
		if asset.IsTrashed && !opts.IncludeTrashed {
			stats.SkippedTrashed++
			continue
		}
		if asset.IsArchived && opts.SkipArchived {
			stats.SkippedArchived++
			continue
		}

		if aset := albumSetBySHA1[sha]; len(aset) > 0 {
			asset.Albums = make([]string, 0, len(aset))
			for name := range aset {
				asset.Albums = append(asset.Albums, name)
			}
			sort.Strings(asset.Albums)
		}

		filteredBySHA1[sha] = asset
		assets = append(assets, asset)

		stats.UniqueAssets++
		stats.TotalUniqueBytes += asset.Size
		if asset.CopyCount > 1 {
			stats.DuplicateCopies += asset.CopyCount - 1
		}
		if asset.MatchedSidecar {
			stats.MatchedSidecars++
		} else {
			stats.UnmatchedAssets++
		}
	}

	// Step 5: Wire up Live Photo pairs (only when both photo and video survived filtering).
	for photoSHA, vidSHA := range livePhotoLinks {
		photo, okP := filteredBySHA1[photoSHA]
		vid, okV := filteredBySHA1[vidSHA]
		if !okP || !okV {
			continue
		}
		photo.LivePhotoVideoSHA1 = vidSHA
		vid.IsLivePhotoVideo = true
		stats.LivePhotoPairs++
	}

	// Step 6: Wire up -edited stacks, merging multiple edited variants of the same original into one stack.
	var stacks []*StackPlan
	if !opts.NoStackEdited {
		editedByOrig := make(map[string][]string)
		for editedSHA, origSHA := range editedLinks {
			edited, okE := filteredBySHA1[editedSHA]
			_, okO := filteredBySHA1[origSHA]
			if !okE || !okO {
				continue
			}
			edited.OriginalOfEditedSHA1 = origSHA
			editedByOrig[origSHA] = append(editedByOrig[origSHA], editedSHA)
		}
		for origSHA, editedSHAs := range editedByOrig {
			sort.Strings(editedSHAs)
			// Edited variant(s) first so the primary cover is the edited photo, original underneath.
			members := append(append([]string(nil), editedSHAs...), origSHA)
			stacks = append(stacks, &StackPlan{
				AssetSHA1s: members,
			})
		}
		sort.Slice(stacks, func(i, j int) bool {
			return stacks[i].AssetSHA1s[0] < stacks[j].AssetSHA1s[0]
		})
		stats.EditedStacks = len(stacks)
	}

	// Deterministic asset ordering: Live Photo videos first, then by source/entry order.
	sort.Slice(assets, func(i, j int) bool {
		if assets[i].IsLivePhotoVideo != assets[j].IsLivePhotoVideo {
			return assets[i].IsLivePhotoVideo
		}
		if assets[i].PrimaryEntry.SourceID != assets[j].PrimaryEntry.SourceID {
			return assets[i].PrimaryEntry.SourceID < assets[j].PrimaryEntry.SourceID
		}
		return assets[i].PrimaryEntry.EntryIndex < assets[j].PrimaryEntry.EntryIndex
	})

	// Step 7: Build AlbumPlans.
	albumMembers := make(map[string][]string)
	for _, asset := range assets {
		if asset.IsLivePhotoVideo {
			continue
		}
		for _, albumName := range asset.Albums {
			albumMembers[albumName] = append(albumMembers[albumName], asset.SHA1Hex)
		}
	}

	albums := make([]*AlbumPlan, 0, len(albumMembers))
	for name, members := range albumMembers {
		albums = append(albums, &AlbumPlan{
			Name:        name,
			Description: albumDescByName[name],
			AssetSHA1s:  members,
		})
	}
	sort.Slice(albums, func(i, j int) bool {
		return albums[i].Name < albums[j].Name
	})
	stats.AlbumCount = len(albums)

	return &ImportPlan{
		Assets:     assets,
		BySHA1:     filteredBySHA1,
		Albums:     albums,
		Stacks:     stacks,
		ScanErrors: scanErrors,
		Stats:      stats,
	}, nil
}

// parseAlbumMetadataJSON recognizes both English "metadata.json" and localized album metadata files
// (such as "Metadaten.json", "metadatos.json", "métadonnées.json") by filename and JSON structure.
func parseAlbumMetadataJSON(lowerFilename, folder string, raw []byte) (AlbumMetadataJSON, bool) {
	if folder == "" {
		return AlbumMetadataJSON{}, false
	}

	// Distinguish from item sidecars: item sidecars have photoTakenTime, creationTime, imageViews, or url.
	var probe struct {
		Title          string        `json:"title"`
		Description    string        `json:"description"`
		Access         string        `json:"access"`
		Date           TimestampJSON `json:"date"`
		Location       string        `json:"location"`
		PhotoTakenTime TimestampJSON `json:"photoTakenTime"`
		CreationTime   TimestampJSON `json:"creationTime"`
		ImageViews     string        `json:"imageViews"`
		URL            string        `json:"url"`
	}
	if json.Unmarshal(raw, &probe) != nil {
		return AlbumMetadataJSON{}, false
	}

	hasItemFields := probe.PhotoTakenTime.Timestamp != "" || probe.CreationTime.Timestamp != "" || probe.ImageViews != "" || probe.URL != ""
	if hasItemFields {
		return AlbumMetadataJSON{}, false
	}

	if lowerFilename == "metadata.json" || probe.Access != "" || (probe.Date.Timestamp != "" && (probe.Title != "" || probe.Description != "")) {
		if probe.Title != "" || probe.Description != "" || probe.Access != "" {
			return AlbumMetadataJSON{
				Title:       probe.Title,
				Description: probe.Description,
				Access:      probe.Access,
				Date:        probe.Date,
				Location:    probe.Location,
			}, true
		}
	}
	return AlbumMetadataJSON{}, false
}

func resolveAlbumForFolder(folder string, albumMeta map[string]AlbumMetadataJSON, opts ScanOptions) (name, desc string, ok bool) {
	if folder == "" {
		return "", "", false
	}

	// If a folder explicitly has an album metadata.json (even if named "Archive" or "2023-05-01"),
	// honor it as a user album!
	if am, hasMeta := albumMeta[folder]; hasMeta {
		title := strings.TrimSpace(am.Title)
		if title == "" {
			title = path.Base(folder)
		}
		if !opts.IncludeUntitledAlbums && isUntitledAlbumName(title) {
			return "", "", false
		}
		return title, strings.TrimSpace(am.Description), true
	}

	if isSpecialNonAlbumFolder(folder) {
		return "", "", false
	}

	base := strings.TrimSpace(path.Base(folder))
	if base == "" || (!opts.IncludeUntitledAlbums && isUntitledAlbumName(base)) {
		return "", "", false
	}
	return base, "", true
}

func fallbackTime(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now().UTC()
	}
	return t.UTC()
}

func sanitizeDisplayFilename(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	name = path.Base(name)
	return strings.TrimSpace(name)
}

func copyWithContext(ctx context.Context, dst io.Writer, src io.Reader) (int64, error) {
	buf := make([]byte, 64*1024)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		n, rerr := src.Read(buf)
		if n > 0 {
			wn, werr := dst.Write(buf[:n])
			total += int64(wn)
			if werr != nil {
				return total, werr
			}
		}
		if rerr == io.EOF {
			return total, nil
		}
		if rerr != nil {
			return total, rerr
		}
	}
}

func readAllWithContext(ctx context.Context, src io.Reader) ([]byte, error) {
	buf := make([]byte, 0, 4096)
	tmp := make([]byte, 32*1024)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n, err := src.Read(tmp)
		if n > 0 {
			buf = append(buf, tmp[:n]...)
		}
		if err == io.EOF {
			return buf, nil
		}
		if err != nil {
			return nil, err
		}
	}
}
