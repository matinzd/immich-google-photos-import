package takeout

import (
	"path"
	"regexp"
	"strings"
)

// MaxLivePhotoVideoBytes caps the size of a video that can be auto-paired as a Live Photo / Motion Photo
// companion video, avoiding false pairings with full-length movies that happen to share a stem.
const MaxLivePhotoVideoBytes = 25 * 1024 * 1024 // 25 MiB

var imageExts = map[string]string{
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".png":  "image/png",
	".gif":  "image/gif",
	".webp": "image/webp",
	".heic": "image/heic",
	".heif": "image/heif",
	".avif": "image/avif",
	".bmp":  "image/bmp",
	".tif":  "image/tiff",
	".tiff": "image/tiff",
	".jp2":  "image/jp2",
	".jxl":  "image/jxl",
	".dng":  "image/x-adobe-dng",
	".cr2":  "image/x-canon-cr2",
	".cr3":  "image/x-canon-cr3",
	".nef":  "image/x-nikon-nef",
	".arw":  "image/x-sony-arw",
	".orf":  "image/x-olympus-orf",
	".rw2":  "image/x-panasonic-rw2",
	".pef":  "image/x-pentax-pef",
	".raf":  "image/x-fuji-raf",
	".srw":  "image/x-samsung-srw",
	".3fr":  "image/x-hasselblad-3fr",
	".raw":  "image/x-raw",
}

var videoExts = map[string]string{
	".mp4":  "video/mp4",
	".mov":  "video/quicktime",
	".m4v":  "video/x-m4v",
	".avi":  "video/x-msvideo",
	".mkv":  "video/x-matroska",
	".webm": "video/webm",
	".3gp":  "video/3gpp",
	".3g2":  "video/3gpp2",
	".mts":  "video/mp2t",
	".m2ts": "video/mp2t",
	".mpg":  "video/mpeg",
	".mpeg": "video/mpeg",
	".wmv":  "video/x-ms-wmv",
	".flv":  "video/x-flv",
	".insv": "video/mp4",
}

// IsImageExt reports whether ext (e.g. ".jpg") is a supported image extension.
func IsImageExt(ext string) bool {
	_, ok := imageExts[strings.ToLower(ext)]
	return ok
}

// IsVideoExt reports whether ext (e.g. ".mp4") is a supported video extension.
func IsVideoExt(ext string) bool {
	_, ok := videoExts[strings.ToLower(ext)]
	return ok
}

// IsLivePhotoStillExt reports whether ext is a still-image format used by Apple Live Photos / Motion Photos.
func IsLivePhotoStillExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".heic", ".heif", ".jpg", ".jpeg":
		return true
	default:
		return false
	}
}

// IsLivePhotoVideoExt reports whether ext is a companion-video format used by Apple Live Photos / Motion Photos.
func IsLivePhotoVideoExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".mov", ".mp4":
		return true
	default:
		return false
	}
}

// IsMediaFilename reports whether name has a supported photo or video extension.
func IsMediaFilename(name string) bool {
	ext := strings.ToLower(path.Ext(name))
	return IsImageExt(ext) || IsVideoExt(ext)
}

// MimeTypeForFilename returns the MIME type for a media filename.
func MimeTypeForFilename(name string) string {
	ext := strings.ToLower(path.Ext(name))
	if mt, ok := imageExts[ext]; ok {
		return mt
	}
	if mt, ok := videoExts[ext]; ok {
		return mt
	}
	return "application/octet-stream"
}

// ShouldIgnorePath filters out OS metadata junk and non-photo Takeout artifacts.
func ShouldIgnorePath(rawPath string) bool {
	if rawPath == "" {
		return true
	}
	parts := strings.Split(rawPath, "/")
	for _, seg := range parts {
		if seg == "__MACOSX" || seg == ".Spotlight-V100" || seg == ".Trashes" {
			return true
		}
	}
	base := parts[len(parts)-1]
	lower := strings.ToLower(base)
	if base == "" || strings.HasPrefix(base, "._") || lower == ".ds_store" || lower == "thumbs.db" || lower == "desktop.ini" {
		return true
	}
	return false
}

// googlePhotosRootNames lists known localized names of the "Google Photos" top-level folder inside Takeout.
var googlePhotosRootNames = map[string]bool{
	"google photos":      true,
	"google fotos":       true,
	"google photo":       true,
	"google foto":        true,
	"google foto's":      true,
	"google fotók":       true,
	"google fotky":       true,
	"google foton":       true,
	"google kuvat":       true,
	"google bilder":      true,
	"google ảnh":         true,
	"google フォト":         true,
	"google фото":        true,
	"google 相册":          true,
	"google 相簿":          true,
	"google 포토":          true,
	"google fotoğraflar": true,
	"google φωτογραφίες": true,
	"صور google":         true,
	"תמונות google":      true,
	"zdjęcia google":     true,
}

// knownNonPhotosProducts lists other common Google Takeout product folders that must never be imported
// as Google Photos even if they happen to contain image/video files.
var knownNonPhotosProducts = map[string]bool{
	"drive":                                true,
	"mail":                                 true,
	"gmail":                                true,
	"youtube":                              true,
	"youtube and youtube music":            true,
	"chrome":                               true,
	"calendar":                             true,
	"contacts":                             true,
	"keep":                                 true,
	"location history":                     true,
	"location history (timeline)":          true,
	"maps":                                 true,
	"maps (your places)":                   true,
	"my activity":                          true,
	"tasks":                                true,
	"voice":                                true,
	"google chat":                          true,
	"hangouts":                             true,
	"fit":                                  true,
	"google play store":                    true,
	"google pay":                           true,
	"home app":                             true,
	"blogger":                              true,
	"classroom":                            true,
	"saved":                                true,
	"android device configuration service": true,
}

// parsedTakeoutPath holds a path normalized relative to the Google Photos root.
type parsedTakeoutPath struct {
	// Product is the Takeout product directory name if discovered under a "Takeout/" segment
	// with an unrecognized product name (used for dynamic locale auto-detection).
	Product string
	// ConfirmedPhotos is true when the path came from a recognized Google Photos root or bare photos layout.
	ConfirmedPhotos bool
	Folder          string
	Filename        string
}

// parseTakeoutPath locates a "Takeout/<product>/" or "Google Photos/" segment anywhere in rawPath
// (handling both archive roots and extracted multi-part layouts such as "takeout-001/Takeout/Google Photos/...").
func parseTakeoutPath(rawPath string) (parsedTakeoutPath, bool) {
	cleaned := strings.Trim(path.Clean(rawPath), "/")
	if cleaned == "" || cleaned == "." {
		return parsedTakeoutPath{}, false
	}

	parts := strings.Split(cleaned, "/")

	// 1. Search for a "Takeout" segment anywhere in the path (handles extracted multi-part dirs).
	takeoutIdx := -1
	for i, seg := range parts {
		if strings.EqualFold(seg, "takeout") {
			takeoutIdx = i
			break
		}
	}

	if takeoutIdx >= 0 {
		rest := parts[takeoutIdx+1:]
		// Need at least <product>/<file> (files directly under Takeout/ like archive_browser.html are skipped).
		if len(rest) < 2 {
			return parsedTakeoutPath{}, false
		}
		prodLower := strings.ToLower(rest[0])
		if googlePhotosRootNames[prodLower] {
			return splitPhotosRel(rest[1:], "", true)
		}
		if looksLikePhotosFolder(rest[0]) {
			return splitPhotosRel(rest, "", true)
		}
		if knownNonPhotosProducts[prodLower] {
			return parsedTakeoutPath{}, false
		}
		// Unknown Takeout product name: could be an unlisted localized Google Photos root (e.g. another language)
		// or another Takeout product. Defer decision to Pass 1 structural detection!
		return splitPhotosRel(rest[1:], prodLower, false)
	}

	// 2. No "Takeout" segment: search for a known localized "Google Photos" segment anywhere in the path.
	for i, seg := range parts {
		if googlePhotosRootNames[strings.ToLower(seg)] {
			return splitPhotosRel(parts[i+1:], "", true)
		}
	}

	// 3. Bare folder layout (e.g. user pointed directly at extracted "Google Photos/" directory).
	return splitPhotosRel(parts, "", true)
}

func splitPhotosRel(parts []string, product string, confirmed bool) (parsedTakeoutPath, bool) {
	if len(parts) == 0 {
		return parsedTakeoutPath{}, false
	}
	if len(parts) == 1 {
		return parsedTakeoutPath{
			Product:         product,
			ConfirmedPhotos: confirmed,
			Folder:          "",
			Filename:        parts[0],
		}, true
	}
	return parsedTakeoutPath{
		Product:         product,
		ConfirmedPhotos: confirmed,
		Folder:          strings.Join(parts[:len(parts)-1], "/"),
		Filename:        parts[len(parts)-1],
	}, true
}

// ExtractTakeoutRelPath strips leading Takeout / Google Photos prefixes and returns (folder, filename, ok).
// It returns ok=false for known non-Photos Takeout products and top-level Takeout files.
func ExtractTakeoutRelPath(rawPath string) (folder string, filename string, ok bool) {
	p, ok := parseTakeoutPath(rawPath)
	if !ok || !p.ConfirmedPhotos {
		return "", "", false
	}
	return p.Folder, p.Filename, true
}

func looksLikePhotosFolder(seg string) bool {
	return isYearFolderName(seg) || isDateOnlyFolderName(seg) || isTrashFolderName(seg) || isArchiveFolderName(seg)
}

// Common localized year-folder patterns in Google Photos Takeout.
var yearFolderPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)^photos?\s+from\s+\d{4}$`),
	regexp.MustCompile(`(?i)^fotos?\s+(von|aus|de|del|do|da)\s+\d{4}$`),
	regexp.MustCompile(`(?i)^photos?\s+de\s+\d{4}$`),
	regexp.MustCompile(`(?i)^foto's\s+uit\s+\d{4}$`),
	regexp.MustCompile(`(?i)^foton\s+från\s+\d{4}$`),
	regexp.MustCompile(`(?i)^bilder\s+fra\s+\d{4}$`),
	regexp.MustCompile(`(?i)^kuvat\s+vuodelta\s+\d{4}$`),
	regexp.MustCompile(`(?i)^zdjęcia\s+z\s+roku\s+\d{4}$`),
	regexp.MustCompile(`(?i)^fotky\s+z\s+roku\s+\d{4}$`),
	regexp.MustCompile(`(?i)^фото\s+за\s+\d{4}(\s+год)?$`),
	regexp.MustCompile(`(?i)^ảnh\s+từ\s+năm\s+\d{4}$`),
	regexp.MustCompile(`^\d{4}年の写真$`),
	regexp.MustCompile(`^\d{4}년\s*사진$`),
	regexp.MustCompile(`^\d{4}\s*年的照片$`),
}

// Old Google Photos Takeout chronological buckets like "2016-05-21".
var dateOnlyFolderPattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

var untitledFolderPattern = regexp.MustCompile(`(?i)^untitled(\s*\(\d+\))?$`)

func isYearFolderName(name string) bool {
	base := path.Base(name)
	for _, re := range yearFolderPatterns {
		if re.MatchString(base) {
			return true
		}
	}
	return false
}

func isDateOnlyFolderName(name string) bool {
	return dateOnlyFolderPattern.MatchString(path.Base(name))
}

func isTrashFolderName(name string) bool {
	// Only top-level Trash folder (not a nested path).
	if strings.Contains(name, "/") {
		return false
	}
	switch strings.ToLower(name) {
	case "trash", "bin", "papierkorb", "corbeille", "papelera", "cestino", "prullenbak", "kosz", "корзина", "ゴミ箱", "휴지통", "回收站", "thùng rác":
		return true
	default:
		return false
	}
}

func isArchiveFolderName(name string) bool {
	if strings.Contains(name, "/") {
		return false
	}
	switch strings.ToLower(name) {
	case "archive", "archiv", "archivo", "archivio", "archief", "archiwum", "архив", "アーカイブ", "보관함", "归档", "lưu trữ":
		return true
	default:
		return false
	}
}

func isSpecialNonAlbumFolder(name string) bool {
	base := strings.ToLower(path.Base(name))
	switch base {
	case "", ".", "failed videos", "locked folder", "print subscriptions", "shared album comments", "hangout", "profile photos":
		return true
	}
	return isYearFolderName(name) || isDateOnlyFolderName(name) || isTrashFolderName(name) || isArchiveFolderName(name)
}

func isUntitledAlbumName(name string) bool {
	return untitledFolderPattern.MatchString(strings.TrimSpace(name))
}

// editedSuffixes lists Google Photos localized "-edited" suffixes.
var editedSuffixes = []string{
	"-edited",
	"-bearbeitet",
	"-modifié",
	"-editado",
	"-modificato",
	"-bewerkte",
	"-redigerad",
	"-redigert",
	"-muokattu",
	"-edytowane",
	"-upraveno",
	"-szerkesztett",
	"-düzenlendi",
	"-измененный",
	"-編集済み",
	"-수정됨",
	"-已编辑",
	"-已編輯",
}

// StripEditedSuffix checks whether filename has a Google Photos "-edited" suffix before its extension
// (or before a duplicate counter like "IMG_1234-edited(1).jpg").
// If so, it returns the unedited filename and true.
func StripEditedSuffix(filename string) (string, bool) {
	ext := path.Ext(filename)
	stem := strings.TrimSuffix(filename, ext)

	// Handle trailing duplicate counter e.g. IMG_1234-edited(1).jpg -> stem="IMG_1234-edited", dup="(1)"
	dup := ""
	if loc := trailingDupRe.FindStringIndex(stem); loc != nil {
		dup = stem[loc[0]:loc[1]]
		stem = stem[:loc[0]]
	}

	lowerStem := strings.ToLower(stem)
	for _, suf := range editedSuffixes {
		if strings.HasSuffix(lowerStem, suf) && len(stem) > len(suf) {
			origStem := stem[:len(stem)-len(suf)]
			return origStem + dup + ext, true
		}
	}
	return filename, false
}

var trailingDupRe = regexp.MustCompile(`\(\d+\)$`)
