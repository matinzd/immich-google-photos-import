package takeout

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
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
	entry      archive.Entry
	folder     string
	filename   string
	sha1Hex    string
	sha1Base64 string
	sidecar    *SidecarJSON
}

// ProgressFunc is called periodically during Pass 1 scanning.
type ProgressFunc func(sourceIdx, totalSources int, sourcePath string, entriesScanned int)

// Scan performs Pass 1 across all Takeout sources (potentially spanning multiple .zip/.tgz parts),
// reads all JSON sidecars and album metadata, hashes media files for exact deduplication,
// resolves sidecars, albums, Live Photo pairs, and -edited photo stacks.
func Scan(ctx context.Context, sources []archive.Source, opts ScanOptions, progress ProgressFunc) (*ImportPlan, error) {
	sidecarsByDir := make(map[string]*DirSidecarIndex)
	albumMetaByDir := make(map[string]AlbumMetadataJSON)
	var occurrences []*mediaOccurrence

	stats := ScanStats{
		SourceCount: len(sources),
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
			folder, filename, ok := ExtractTakeoutRelPath(entry.RawPath)
			if !ok {
				return nil
			}

			lowerName := strings.ToLower(filename)

			// Handle JSON metadata files (sidecars and album metadata.json).
			if strings.HasSuffix(lowerName, ".json") {
				if entry.Size == 0 || entry.Size > 16*1024*1024 {
					return nil
				}
				rc, err := open()
				if err != nil {
					return fmt.Errorf("open json %q in %q: %w", entry.RawPath, src.Path(), err)
				}
				raw, readErr := io.ReadAll(rc)
				_ = rc.Close()
				if readErr != nil {
					return fmt.Errorf("read json %q in %q: %w", entry.RawPath, src.Path(), readErr)
				}

				if lowerName == "metadata.json" && folder != "" {
					var am AlbumMetadataJSON
					if json.Unmarshal(raw, &am) == nil && (am.Title != "" || am.Description != "" || am.Access != "") {
						albumMetaByDir[folder] = am
					}
					return nil
				}

				var sc SidecarJSON
				if json.Unmarshal(raw, &sc) == nil && sc.IsItemSidecar() {
					idx := sidecarsByDir[folder]
					if idx == nil {
						idx = NewDirSidecarIndex()
						sidecarsByDir[folder] = idx
					}
					idx.Add(filename, sc)
				}
				return nil
			}

			// Handle media files.
			if !IsMediaFilename(filename) || entry.Size <= 0 {
				return nil
			}

			rc, err := open()
			if err != nil {
				return fmt.Errorf("open media %q in %q: %w", entry.RawPath, src.Path(), err)
			}
			h := sha1.New()
			n, copyErr := io.Copy(h, rc)
			_ = rc.Close()
			if copyErr != nil {
				return fmt.Errorf("hash media %q in %q: %w", entry.RawPath, src.Path(), copyErr)
			}
			if n == 0 {
				return nil
			}
			sum := h.Sum(nil)
			entry.Size = n

			stats.TotalMediaEntries++
			occurrences = append(occurrences, &mediaOccurrence{
				entry:      entry,
				folder:     folder,
				filename:   filename,
				sha1Hex:    hex.EncodeToString(sum),
				sha1Base64: base64.StdEncoding.EncodeToString(sum),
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

	// Step 2: Match sidecars for every media occurrence across all parts (by directory).
	// Also index occurrences per directory to support Live Photo companion metadata & pairing,
	// and -edited photo stacking.
	occsByDir := make(map[string][]*mediaOccurrence)
	for _, occ := range occurrences {
		occsByDir[occ.folder] = append(occsByDir[occ.folder], occ)
		if idx := sidecarsByDir[occ.folder]; idx != nil {
			if sc, ok := idx.Match(occ.filename); ok {
				occ.sidecar = sc
			}
		}
	}

	// Live Photo companion sidecar inheritance: if a video (e.g. IMG_1234.MP4) has no sidecar of its own,
	// check if a same-stem still photo in the same directory has one.
	livePhotoLinks := make(map[string]string) // photoSHA1 -> videoSHA1
	editedLinks := make(map[string]string)    // editedSHA1 -> originalSHA1

	for _, dirOccs := range occsByDir {
		imagesByStem := make(map[string]*mediaOccurrence)
		videosByStem := make(map[string]*mediaOccurrence)
		byLowerName := make(map[string]*mediaOccurrence)

		for _, occ := range dirOccs {
			lower := strings.ToLower(occ.filename)
			byLowerName[lower] = occ
			ext := strings.ToLower(path.Ext(lower))
			stem := strings.TrimSuffix(lower, ext)
			if IsImageExt(ext) {
				if _, exists := imagesByStem[stem]; !exists {
					imagesByStem[stem] = occ
				}
			} else if IsVideoExt(ext) {
				if _, exists := videosByStem[stem]; !exists {
					videosByStem[stem] = occ
				}
			}
		}

		// Pair Live Photos (still image + companion .mp4/.mov with identical stem in the same directory).
		for stem, imgOcc := range imagesByStem {
			vidOcc, ok := videosByStem[stem]
			if !ok || imgOcc.sha1Hex == vidOcc.sha1Hex {
				continue
			}
			// Share sidecar if one side is missing it.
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
					// Google Photos sometimes outputs edited JPEG from an original HEIC/PNG with same stem.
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

		// Folder-level flags (Trash / Archive / Album).
		if isTrashFolderName(occ.folder) {
			asset.IsTrashed = true
		}
		if isArchiveFolderName(occ.folder) {
			asset.IsArchived = true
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
			// Restore untruncated original filename from sidecar title if it matches the same extension
			// (avoid renaming an -edited photo or Live Photo video to the original's title).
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

		// Attach sorted album names.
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

	// Step 6: Wire up -edited stacks (edited photo as primary cover, original underneath).
	var stacks []*StackPlan
	if !opts.NoStackEdited {
		for editedSHA, origSHA := range editedLinks {
			edited, okE := filteredBySHA1[editedSHA]
			_, okO := filteredBySHA1[origSHA]
			if !okE || !okO {
				continue
			}
			edited.OriginalOfEditedSHA1 = origSHA
			stacks = append(stacks, &StackPlan{
				AssetSHA1s: []string{editedSHA, origSHA},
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
		// Don't add hidden Live Photo companion videos separately to albums when the photo itself is in the album.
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
		Assets: assets,
		BySHA1: filteredBySHA1,
		Albums: albums,
		Stacks: stacks,
		Stats:  stats,
	}, nil
}

func resolveAlbumForFolder(folder string, albumMeta map[string]AlbumMetadataJSON, opts ScanOptions) (name, desc string, ok bool) {
	if folder == "" || isSpecialNonAlbumFolder(folder) {
		return "", "", false
	}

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

	// No metadata.json, but folder is not a year/special folder (e.g. older Takeout or custom album folder).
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
	// Keep only the basename and strip path separators just in case.
	name = strings.ReplaceAll(name, "\\", "/")
	name = path.Base(name)
	return strings.TrimSpace(name)
}
