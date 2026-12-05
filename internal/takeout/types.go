package takeout

import (
	"strconv"
	"time"

	"github.com/matinzd/immich-google-photos-import/internal/archive"
)

// TimestampJSON represents Google Takeout's timestamp object.
type TimestampJSON struct {
	Timestamp string `json:"timestamp"`
	Formatted string `json:"formatted"`
}

// Time parses the Unix epoch timestamp in seconds (including negative pre-1970 timestamps).
func (t TimestampJSON) Time() (time.Time, bool) {
	if t.Timestamp == "" {
		return time.Time{}, false
	}
	sec, err := strconv.ParseInt(t.Timestamp, 10, 64)
	if err != nil || sec == 0 {
		return time.Time{}, false
	}
	return time.Unix(sec, 0).UTC(), true
}

// GeoDataJSON represents latitude/longitude/altitude metadata in Google Takeout JSON.
type GeoDataJSON struct {
	Latitude      float64 `json:"latitude"`
	Longitude     float64 `json:"longitude"`
	Altitude      float64 `json:"altitude"`
	LatitudeSpan  float64 `json:"latitudeSpan"`
	LongitudeSpan float64 `json:"longitudeSpan"`
}

// Valid reports whether the coordinates contain a non-zero GPS location.
func (g GeoDataJSON) Valid() bool {
	if g.Latitude == 0 && g.Longitude == 0 {
		return false
	}
	if g.Latitude < -90 || g.Latitude > 90 || g.Longitude < -180 || g.Longitude > 180 {
		return false
	}
	return true
}

// PersonJSON represents a tagged person in Google Photos metadata.
type PersonJSON struct {
	Name string `json:"name"`
}

// SidecarJSON represents the per-item metadata JSON produced by Google Photos Takeout.
type SidecarJSON struct {
	Title          string        `json:"title"`
	Description    string        `json:"description"`
	ImageViews     string        `json:"imageViews"`
	CreationTime   TimestampJSON `json:"creationTime"`
	PhotoTakenTime TimestampJSON `json:"photoTakenTime"`
	GeoData        GeoDataJSON   `json:"geoData"`
	GeoDataExif    GeoDataJSON   `json:"geoDataExif"`
	People         []PersonJSON  `json:"people"`
	Favorited      bool          `json:"favorited"`
	Archived       bool          `json:"archived"`
	Trashed        bool          `json:"trashed"`
	URL            string        `json:"url"`
}

// IsItemSidecar returns true if the JSON object looks like a Google Photos media sidecar
// rather than an unrelated JSON document.
func (s SidecarJSON) IsItemSidecar() bool {
	return s.Title != "" || s.PhotoTakenTime.Timestamp != "" || s.CreationTime.Timestamp != "" || s.URL != ""
}

// BestTime returns the preferred capture timestamp (photoTakenTime, falling back to creationTime).
func (s SidecarJSON) BestTime() (time.Time, bool) {
	if t, ok := s.PhotoTakenTime.Time(); ok {
		return t, true
	}
	if t, ok := s.CreationTime.Time(); ok {
		return t, true
	}
	return time.Time{}, false
}

// BestGeo returns the preferred GPS coordinates (geoData over geoDataExif, since geoData holds user edits).
func (s SidecarJSON) BestGeo() (GeoDataJSON, bool) {
	if s.GeoData.Valid() {
		return s.GeoData, true
	}
	if s.GeoDataExif.Valid() {
		return s.GeoDataExif, true
	}
	return GeoDataJSON{}, false
}

// AlbumMetadataJSON represents the folder-level metadata.json inside Google Photos album folders.
type AlbumMetadataJSON struct {
	Title       string        `json:"title"`
	Description string        `json:"description"`
	Access      string        `json:"access"`
	Date        TimestampJSON `json:"date"`
	Location    string        `json:"location"`
}

// ScanError records a non-fatal per-entry read/hash failure during Pass 1 scanning.
type ScanError struct {
	SourcePath string `json:"sourcePath"`
	EntryPath  string `json:"entryPath"`
	Error      string `json:"error"`
}

// UniqueAsset represents a single deduplicated photo or video to import into Immich.
type UniqueAsset struct {
	SHA1Hex    string
	SHA1Base64 string

	// PrimaryEntry is the archive/directory entry from which asset bytes will be read.
	PrimaryEntry archive.Entry

	// Filename is the clean filename sent to Immich.
	Filename string
	Size     int64

	// Metadata resolved from matched sidecar(s) across all parts/folders.
	TakenAt        time.Time
	HasSidecarTime bool
	ModifiedAt     time.Time
	Description    string
	HasGeo         bool
	Latitude       float64
	Longitude      float64
	IsFavorite     bool
	IsArchived     bool
	IsTrashed      bool

	// Albums contains sorted, deduplicated album names this asset belongs to.
	Albums []string

	// LivePhotoVideoSHA1 is set on a Live Photo still image to reference its companion video.
	LivePhotoVideoSHA1 string
	// IsLivePhotoVideo is true when this video is linked as a Live Photo companion.
	IsLivePhotoVideo bool

	// OriginalOfEditedSHA1 is set on an -edited photo to reference its original photo for stacking.
	OriginalOfEditedSHA1 string

	MatchedSidecar bool
	CopyCount      int
}

// AlbumPlan describes an Immich album to create/update and its member assets.
type AlbumPlan struct {
	Name        string
	Description string
	AssetSHA1s  []string
}

// StackPlan describes an Immich asset stack. AssetSHA1s[0] is the primary (cover) asset.
type StackPlan struct {
	AssetSHA1s []string
}

// ScanOptions controls how Takeout archives are filtered and resolved.
type ScanOptions struct {
	IncludeTrashed        bool
	SkipArchived          bool
	IncludeUntitledAlbums bool
	NoAlbums              bool
	NoStackEdited         bool
	Verbose               bool
}

// ScanStats summarizes what Pass 1 discovered across all Takeout parts.
type ScanStats struct {
	SourceCount       int   `json:"sourceCount"`
	TotalEntries      int   `json:"totalEntries"`
	TotalMediaEntries int   `json:"totalMediaEntries"`
	UniqueAssets      int   `json:"uniqueAssets"`
	DuplicateCopies   int   `json:"duplicateCopies"`
	MatchedSidecars   int   `json:"matchedSidecars"`
	UnmatchedAssets   int   `json:"unmatchedAssets"`
	SkippedTrashed    int   `json:"skippedTrashed"`
	SkippedArchived   int   `json:"skippedArchived"`
	AlbumCount        int   `json:"albumCount"`
	LivePhotoPairs    int   `json:"livePhotoPairs"`
	EditedStacks      int   `json:"editedStacks"`
	ScanErrors        int   `json:"scanErrors"`
	TotalUniqueBytes  int64 `json:"totalUniqueBytes"`
}

// ImportPlan is the fully resolved, cross-part plan ready for Pass 2 execution.
type ImportPlan struct {
	Assets     []*UniqueAsset
	BySHA1     map[string]*UniqueAsset
	Albums     []*AlbumPlan
	Stacks     []*StackPlan
	ScanErrors []ScanError
	Stats      ScanStats
}
