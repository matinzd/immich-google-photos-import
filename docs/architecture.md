# How It Works

`immich-google-photos-import` uses a two-pass design so media files, sidecar JSONs, album memberships, Live Photos, and `-edited` pairs are resolved accurately even when split across multiple archive parts.

## Pass 1: Global Scan & Indexing

1. **Multi-part discovery**: Accepts `.zip`, `.tgz`, `.tar.gz`, directories of archive parts, extracted Takeout folders (including multi-part extracted layouts like `takeout-001/Takeout/Google Photos/...`), or mixed formats. Non-Photos Takeout products (`Drive`, `Mail`, `YouTube`, etc.) and OS junk (`__MACOSX`, `.DS_Store`) are excluded, while localized Google Photos roots and album metadata files (`Metadaten.json`, etc.) are detected automatically.
2. **Sidecar matching**: Loads all `.json` metadata files across every part and matches them per directory using a multi-tier matcher handling:
   - Modern `.supplemental-metadata.json` and legacy `.json` sidecars
   - Google's 46–51 character filename truncation (`.suppl.json`, `.supplemental-m.json`, truncated extensions)
   - Shifted duplicate counters (`IMG_1234(1).jpg` ↔ `IMG_1234.jpg.supplemental-metadata(1).json`)
   - Sanitized special characters via internal JSON `"title"` fallback
   - Localized `-edited` variants inheriting their original photo's metadata
3. **SHA-1 deduplication**: Computes SHA-1 checksums across all parts (context-aware for responsive `Ctrl-C`). Identical copies appearing in both year folders and album folders are merged into a single asset carrying all album memberships, favorite/archive flags, descriptions, and GPS coordinates. Corrupt entries are recorded as scan errors without aborting the rest of the scan.
4. **Live Photos & edited stacks**:
   - Pairs `.heic`/`.heif`/`.jpg` stills with same-stem `.mov`/`.mp4` companion videos ≤ 25 MiB deterministically.
   - Pairs `-edited` (and localized variants) with their original photos, merging multiple edited variants of the same original into one stack.

## Pass 2: Preflight, Streaming Upload & Organization

1. **Checkpoints & preflight**: Checks the atomic, server/user-bound `--state-file` and runs `POST /api/assets/bulk-upload-check` (Base64 SHA-1) so existing Immich assets are skipped without re-uploading while still being added to their albums. Duplicates in Immich's Trash are flagged and kept out of albums.
2. **Bounded streaming uploads**:
   - `.zip` and directory sources stream directly via concurrent random access (`io.Pipe`).
   - Each `.tgz`/`.tar.gz` part is streamed once through a bounded worker pool (in memory up to 16 MiB, temp file for larger videos, deleted immediately after upload).
   - Active multi-GB video transfers are protected by an idle-progress watchdog rather than a fixed total request timeout, and HTTP redirects are refused so `x-api-key` is never leaked.
3. **Metadata, Live Photos, albums & stacks**:
   - Links Live Photo videos either during `POST /api/assets` or post-upload via `PUT /api/assets/{id}` (`livePhotoVideoId`).
   - Preserves EXIF capture timezones by default (`photoTakenTime` is sent as `fileCreatedAt` fallback; pass `--override-exif-date` to force UTC `dateTimeOriginal`), applies `description` and GPS via `PUT /api/assets/{id}`, and selects `visibility: "archive"` vs legacy `isArchived` based on the Immich server version (`< v1.133.0`).
   - Creates or appends to owned Immich albums (checking per-asset responses) and stacks `-edited` images as primary covers via `POST /api/stacks`.
