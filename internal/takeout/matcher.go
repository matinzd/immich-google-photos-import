package takeout

import (
	"path"
	"strings"
)

const supplementalSuffix = ".supplemental-metadata"

// SidecarRecord holds a parsed JSON sidecar and its filename within a directory.
type SidecarRecord struct {
	Filename      string
	LowerFilename string
	// StemNoJSON is LowerFilename without the trailing ".json".
	StemNoJSON string
	// DupSuffix is any trailing "(N)" right before ".json" (e.g. "(1)"), and StemNoDup is StemNoJSON without it.
	DupSuffix string
	StemNoDup string
	Data      SidecarJSON
}

// DirSidecarIndex indexes all item sidecar JSONs in a single Takeout directory (merged across all archive parts).
type DirSidecarIndex struct {
	records         []*SidecarRecord
	byLowerFilename map[string]*SidecarRecord
	byLowerTitle    map[string][]*SidecarRecord
	bySanitized     map[string][]*SidecarRecord
}

// NewDirSidecarIndex creates a lookup index for a directory's sidecars.
func NewDirSidecarIndex() *DirSidecarIndex {
	return &DirSidecarIndex{
		byLowerFilename: make(map[string]*SidecarRecord),
		byLowerTitle:    make(map[string][]*SidecarRecord),
		bySanitized:     make(map[string][]*SidecarRecord),
	}
}

// Add inserts a parsed sidecar file into the directory index.
func (idx *DirSidecarIndex) Add(filename string, data SidecarJSON) {
	lower := strings.ToLower(filename)
	if _, exists := idx.byLowerFilename[lower]; exists {
		return
	}
	stemNoJSON := strings.TrimSuffix(lower, ".json")
	dup := ""
	stemNoDup := stemNoJSON
	if loc := trailingDupRe.FindStringIndex(stemNoJSON); loc != nil {
		dup = stemNoJSON[loc[0]:loc[1]]
		stemNoDup = stemNoJSON[:loc[0]]
	}

	rec := &SidecarRecord{
		Filename:      filename,
		LowerFilename: lower,
		StemNoJSON:    stemNoJSON,
		DupSuffix:     dup,
		StemNoDup:     stemNoDup,
		Data:          data,
	}
	idx.records = append(idx.records, rec)
	idx.byLowerFilename[lower] = rec

	if data.Title != "" {
		lt := strings.ToLower(data.Title)
		idx.byLowerTitle[lt] = append(idx.byLowerTitle[lt], rec)
		st := sanitizeTakeoutName(lt)
		if st != lt {
			idx.bySanitized[st] = append(idx.bySanitized[st], rec)
		}
	}
}

// Match finds the best matching sidecar JSON for mediaFilename using a multi-tier strategy:
//  1. Exact modern (.supplemental-metadata.json) and legacy (.json) matches
//  2. Shifted duplicate counters: foo(1).jpg -> foo.jpg.supplemental-metadata(1).json / foo.jpg(1).json
//  3. Truncated sidecar names (Google Takeout's ~46-51 char filename cap)
//  4. Extension-dropped legacy sidecar (foo.json for foo.jpg)
//  5. Internal JSON "title" field match (including sanitized characters)
//  6. Inherit original's sidecar for "-edited" variants
func (idx *DirSidecarIndex) Match(mediaFilename string) (*SidecarJSON, bool) {
	if idx == nil || len(idx.records) == 0 {
		return nil, false
	}
	if rec := idx.matchDirect(mediaFilename); rec != nil {
		return &rec.Data, true
	}
	// Tier 6: -edited variants inherit their original photo's metadata.
	if orig, ok := StripEditedSuffix(mediaFilename); ok {
		if rec := idx.matchDirect(orig); rec != nil {
			return &rec.Data, true
		}
	}
	return nil, false
}

func (idx *DirSidecarIndex) matchDirect(mediaFilename string) *SidecarRecord {
	lower := strings.ToLower(mediaFilename)

	// Tier 1: Exact modern & legacy sidecars.
	if rec, ok := idx.byLowerFilename[lower+supplementalSuffix+".json"]; ok {
		return rec
	}
	if rec, ok := idx.byLowerFilename[lower+".json"]; ok {
		return rec
	}

	// Parse extension and optional duplicate counter "(N)" from media filename:
	// e.g. "IMG_1234(1).jpg" -> stem="img_1234", dup="(1)", ext=".jpg", unnumbered="img_1234.jpg"
	ext := strings.ToLower(path.Ext(lower))
	stem := strings.TrimSuffix(lower, ext)
	dup := ""
	stemNoDup := stem
	if loc := trailingDupRe.FindStringIndex(stem); loc != nil {
		dup = stem[loc[0]:loc[1]]
		stemNoDup = stem[:loc[0]]
	}
	unnumbered := stemNoDup + ext

	// Tier 2: Shifted duplicate counter (exact modern & legacy).
	if dup != "" {
		if rec, ok := idx.byLowerFilename[unnumbered+supplementalSuffix+dup+".json"]; ok {
			return rec
		}
		if rec, ok := idx.byLowerFilename[unnumbered+dup+".json"]; ok {
			return rec
		}
	}

	// Tier 3: Truncated sidecar matching (Google Takeout's 46-51 char truncation).
	// Expected full prefixes before truncation and before "(N).json":
	//   - modern: "<unnumbered>.supplemental-metadata" (and "<lower>.supplemental-metadata" if media has dup as part of name)
	//   - sanitized versions (where special chars became "_")
	if rec := idx.matchTruncated(lower, unnumbered, dup); rec != nil {
		return rec
	}

	// Tier 4: Extension-dropped legacy sidecar (e.g. IMG_1234.json for IMG_1234.jpg or IMG_1234.mp4).
	if stem != "" {
		if rec, ok := idx.byLowerFilename[stem+".json"]; ok {
			return rec
		}
		if dup != "" {
			if rec, ok := idx.byLowerFilename[stemNoDup+dup+".json"]; ok {
				return rec
			}
		}
	}

	// Tier 5: Internal "title" field match.
	if rec := idx.matchByTitle(lower, unnumbered, dup); rec != nil {
		return rec
	}

	return nil
}

func (idx *DirSidecarIndex) matchTruncated(lower, unnumbered, dup string) *SidecarRecord {
	// Build candidate full target strings (before ".json" and before shifted dup).
	targets := []string{
		unnumbered + supplementalSuffix,
		sanitizeTakeoutName(unnumbered) + supplementalSuffix,
	}
	if dup != "" {
		// In case "(1)" was originally part of the filename, not a Takeout duplicate suffix.
		targets = append(targets,
			lower+supplementalSuffix,
			sanitizeTakeoutName(lower)+supplementalSuffix,
		)
	}

	var best *SidecarRecord
	bestLen := 0

	for _, rec := range idx.records {
		// Enforce duplicate counter consistency:
		// If media has "(1)", sidecar must have "(1)" (either as DupSuffix or embedded in StemNoDup).
		// If media has no dup counter, sidecar must not have a DupSuffix.
		if dup == "" && rec.DupSuffix != "" {
			continue
		}
		if dup != "" && rec.DupSuffix != dup && !strings.Contains(rec.StemNoDup, dup) {
			continue
		}

		cand := rec.StemNoDup
		// Also handle a trailing dot stripped or kept during truncation (e.g. "foo.jpg.suppl" or "foo.jpg.").
		if len(cand) == 0 {
			continue
		}

		matched := false
		for _, target := range targets {
			if !strings.HasPrefix(target, cand) {
				continue
			}
			// Guard against accidental short-prefix collisions (e.g. "a.json" matching "a_long_name.jpg"):
			// Valid truncation happens either:
			//  (a) inside ".supplemental-metadata" (cand is longer than media filename, e.g. "foo.jpg.supp"), OR
			//  (b) at Google Takeout's ~46 char boundary (len(cand) >= 40), OR
			//  (c) internal title matches the media filename.
			baseNameLen := len(unnumbered)
			if len(cand) > baseNameLen || len(cand) >= 40 || titleMatches(rec.Data.Title, lower, unnumbered) {
				matched = true
				break
			}
		}

		if matched && len(cand) > bestLen {
			best = rec
			bestLen = len(cand)
		}
	}

	return best
}

func (idx *DirSidecarIndex) matchByTitle(lower, unnumbered, dup string) *SidecarRecord {
	lookup := func(key string) []*SidecarRecord {
		if recs := idx.byLowerTitle[key]; len(recs) > 0 {
			return recs
		}
		if recs := idx.bySanitized[key]; len(recs) > 0 {
			return recs
		}
		return nil
	}

	pick := func(recs []*SidecarRecord) *SidecarRecord {
		for _, rec := range recs {
			if rec.DupSuffix == dup {
				return rec
			}
		}
		return nil
	}

	if rec := pick(lookup(lower)); rec != nil {
		return rec
	}
	if dup != "" {
		if rec := pick(lookup(unnumbered)); rec != nil {
			return rec
		}
	}
	sanLower := sanitizeTakeoutName(lower)
	if sanLower != lower {
		if rec := pick(lookup(sanLower)); rec != nil {
			return rec
		}
	}
	return nil
}

func titleMatches(title, lower, unnumbered string) bool {
	if title == "" {
		return false
	}
	lt := strings.ToLower(title)
	if lt == lower || lt == unnumbered {
		return true
	}
	st := sanitizeTakeoutName(lt)
	return st == lower || st == unnumbered
}

// sanitizeTakeoutName mirrors Google Takeout's filename sanitization on disk, where certain
// special characters present in the JSON "title" become "_" on disk.
func sanitizeTakeoutName(s string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case '<', '>', ':', '"', '/', '\\', '|', '?', '*', '#', '%', '&', ';', '+', '=', '{', '}', '\'', '!', '~':
			return '_'
		default:
			return r
		}
	}, s)
}
