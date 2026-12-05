package takeout

import (
	"path"
	"regexp"
	"strings"
)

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

// googlePhotosRootNames lists localized names of the "Google Photos" top-level folder inside Takeout.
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
	"google フォト":         true,
	"google фото":        true,
	"google 相册":          true,
	"google 相簿":          true,
	"google 포토":          true,
	"google fotoğraflar": true,
	"zdjęcia google":     true,
}

// ExtractTakeoutRelPath strips leading "Takeout/Google Photos/" (or localized variants)
// and returns (folder, filename, ok). ok is false if the path belongs to a different
// Takeout product (e.g. "Takeout/Drive/...") or is a root-level non-folder Takeout file.
func ExtractTakeoutRelPath(rawPath string) (folder string, filename string, ok bool) {
	cleaned := strings.Trim(path.Clean(rawPath), "/")
	if cleaned == "" || cleaned == "." {
		return "", "", false
	}

	parts := strings.Split(cleaned, "/")

	// Find "Takeout" prefix if present.
	if len(parts) >= 2 && strings.EqualFold(parts[0], "takeout") {
		parts = parts[1:]
		// Inside Takeout/, the first segment is the Google product name.
		if len(parts) < 2 {
			// Root-level file inside Takeout/ (like archive_browser.html)
			return "", "", false
		}
		if googlePhotosRootNames[strings.ToLower(parts[0])] {
			parts = parts[1:]
		} else if !looksLikePhotosFolder(parts[0]) {
			// Belongs to another Takeout product (Drive, Mail, YouTube, etc.)
			return "", "", false
		}
	} else if len(parts) >= 2 && googlePhotosRootNames[strings.ToLower(parts[0])] {
		parts = parts[1:]
	}

	if len(parts) == 1 {
		// File sitting directly in Google Photos root (e.g., print-subscriptions.json, shared_album_comments.json)
		return "", parts[0], true
	}

	filename = parts[len(parts)-1]
	folder = strings.Join(parts[:len(parts)-1], "/")
	return folder, filename, true
}

func looksLikePhotosFolder(seg string) bool {
	return isYearFolderName(seg) || isTrashFolderName(seg) || isArchiveFolderName(seg)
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
	regexp.MustCompile(`^\d{4}年の写真$`),
	regexp.MustCompile(`^\d{4}년\s*사진$`),
	regexp.MustCompile(`^\d{4}\s*年的照片$`),
}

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

func isTrashFolderName(name string) bool {
	switch strings.ToLower(path.Base(name)) {
	case "trash", "bin", "papierkorb", "corbeille", "papelera", "cestino", "prullenbak", "kosz", "корзина", "ゴミ箱", "휴지통", "回收站":
		return true
	default:
		return false
	}
}

func isArchiveFolderName(name string) bool {
	switch strings.ToLower(path.Base(name)) {
	case "archive", "archiv", "archivo", "archivio", "archief", "archiwum", "архив", "アーカイブ", "보관함", "归档":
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
	return isYearFolderName(name) || isTrashFolderName(name) || isArchiveFolderName(name)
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
