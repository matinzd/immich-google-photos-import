# immich-google-photos-import

A fast, zero-dependency Go CLI tool for importing **Google Photos Takeout** archives (`.zip`, `.tgz`, `.tar.gz`, or already-extracted folders) — including **multi-part** exports — directly into [Immich](https://immich.app/) without extracting full archives to disk.

## Features

- **Multi-part `.zip`, `.tgz`, `.tar.gz`, and extracted directories**: Pass multiple archive parts, shell globs (`takeout-*.zip`, `takeout-*.tgz`), a directory containing all parts, extracted multi-part directories (`takeout-001/Takeout/Google Photos/...`), or even a mix of `.zip` and `.tgz` parts.
- **Bounded memory & disk usage**: Reads `.zip` parts directly via random access and streams `.tgz`/`.tar.gz` parts with bounded per-worker spooling (in memory up to 16 MiB, temporary file for larger videos, deleted immediately after upload).
- **Cross-part sidecar matching**: Resolves JSON metadata even when a media file and its sidecar live in different archive parts, including Google Takeout quirks:
  - Modern `.supplemental-metadata.json` and legacy `.json` sidecars
  - Google's 46–51 character filename truncation (`.suppl.json`, `.supplemental-m.json`, truncated extensions)
  - Shifted duplicate counters (`IMG_1234(1).jpg` ↔ `IMG_1234.jpg.supplemental-metadata(1).json`)
  - Sanitized special characters via internal JSON `"title"` fallback
  - Localized `-edited` variants inheriting their original photo's metadata
  - Localized Google Photos roots and album metadata files
- **Cross-folder & cross-part deduplication**: Deduplicates identical media files across year folders and album folders by SHA-1 before uploading, merging all album memberships and metadata flags.
- **Immich preflight deduplication**: Uses `POST /api/assets/bulk-upload-check` (Base64 SHA-1) so assets already on your Immich server are not re-uploaded while still being added to their albums (and warns if duplicates exist in Immich's Trash).
- **Full metadata preservation**: Applies `description`, GPS coordinates (`geoData`), `favorited`, and `archived` (`visibility: "archive"`, with version-aware legacy `isArchived` support for Immich `< v1.133.0`), plus `photoTakenTime` as `fileCreatedAt` fallback (and optional `--override-exif-date`).
- **Albums**: Recreates Google Photos albums (using album `metadata.json` titles and descriptions) or appends to existing owned Immich albums.
- **Live Photos**: Pairs still images (`.HEIC`/`.HEIF`/`.JPG`) with short companion videos (`.MOV`/`.MP4` ≤ 25 MiB) across parts and links `livePhotoVideoId` either on upload or via `PUT /api/assets/{id}`.
- **Edited photo stacking**: Stacks `-edited` versions with their originals (`POST /api/stacks`) with the edited photo as the primary cover.
- **Resumable & dry-run friendly**: Supports `--dry-run`, atomic server/user-bound `--state-file` checkpoints with graceful `Ctrl-C` handling, retries with backoff, and `--json-report`.

## Requesting Your Google Photos Data (Google Takeout)

1. Go to [Google Takeout](https://takeout.google.com/) and sign in to your Google account.
2. Under **Select data to include**, click **Deselect all**.
3. Scroll down and check **Google Photos**.
   - Click **All photo albums included** if you want to select specific years or albums. For a complete migration (including all albums and chronological folders), leave everything selected.
4. Scroll to the bottom and click **Next step**.
5. Configure the export options:
   - **Destination**: Choose **Send download link via email** (or your preferred cloud storage option).
   - **Frequency**: **Export once**.
   - **File type**: `.zip` is recommended (allows direct random-access uploads without spooling), though `.tgz` is also fully supported.
   - **File size**: Choose `10 GB` or `50 GB` to minimize the number of archive parts you have to download. Note that Google Takeout splits archives larger than 2 GB using ZIP64 (supported by this tool) or multiple parts automatically.
6. Click **Create export**. Google will prepare your archive(s) and email you when they are ready (this can take anywhere from a few minutes to a couple of days for large libraries).
7. Download **all** archive parts (e.g., `takeout-...-001.zip`, `takeout-...-002.zip`, ...) into a single folder.
   - **Do not extract them** — this tool reads `.zip` and `.tgz` parts directly.
   - **Pass all parts together** in a single run so photos, sidecar `.json` files, albums, and Live Photos split across different archive parts are matched properly.

> **Tip (Immich API Key):** In Immich, go to **Account Settings → API Keys → New API Key** to create a key. If using scoped permissions, grant: `user.read`, `asset.upload`, `asset.update`, `album.read`, `album.create`, `albumAsset.create`, and `stack.create`. Prefer setting `IMMICH_API_KEY` as an environment variable rather than passing `--api-key` on the command line (which is visible in process listings).

## Installation

### Option 1: Install Script (macOS & Linux)

Downloads the latest prebuilt binary from [GitHub Releases](https://github.com/matinzd/immich-google-photos-import/releases) and verifies its SHA-256 checksum:

```bash
curl -fsSL https://raw.githubusercontent.com/matinzd/immich-google-photos-import/main/install.sh | sh
```

You can customize the target directory or version by passing environment variables to `sh`:

```bash
curl -fsSL https://raw.githubusercontent.com/matinzd/immich-google-photos-import/main/install.sh | \
  IGPI_VERSION=v0.1.0 INSTALL_DIR="$HOME/.local/bin" sh
```

### Option 2: `go install` (macOS, Linux & Windows)

Requires Go 1.24+:

```bash
go install github.com/matinzd/immich-google-photos-import/cmd/immich-google-photos-import@latest
```

### Option 3: Prebuilt Binaries (GitHub Releases)

Download the archive for your OS and architecture (`darwin`, `linux`, `windows` for `amd64` and `arm64`) from the [Releases](https://github.com/matinzd/immich-google-photos-import/releases) page, extract it, and place the binary on your `PATH`.

### Option 4: Build from Source

```bash
git clone https://github.com/matinzd/immich-google-photos-import.git
cd immich-google-photos-import
make build
```

## Usage

```bash
# Set credentials via environment variables (recommended)
export IMMICH_URL="https://photos.example.com"
export IMMICH_API_KEY="your-immich-api-key"

# 1. Preview what will be imported (offline or with Immich duplicate check)
immich-google-photos-import --dry-run ~/Downloads/takeout-*.zip

# 2. Import multi-part .zip archives
immich-google-photos-import --state-file import-state.json ~/Downloads/takeout-*.zip

# 3. Import multi-part .tgz / .tar.gz archives
immich-google-photos-import --state-file import-state.json ~/Downloads/takeout-*.tgz

# 4. Import all archive parts inside a directory (or an already-extracted Takeout directory)
immich-google-photos-import --state-file import-state.json ~/Downloads/google-takeout/
```

## Flags

| Flag | Default | Description |
| --- | --- | --- |
| `--url` | `$IMMICH_URL` | Immich server URL (e.g. `http://localhost:2283` or `https://photos.example.com`) |
| `--api-key` | `$IMMICH_API_KEY` | Immich API key (prefer `IMMICH_API_KEY` env var; redacted in `--help`) |
| `--concurrency` | `4` | Concurrent upload workers |
| `--dry-run` | `false` | Scan and print plan without uploading or modifying Immich |
| `--no-albums` | `false` | Skip creating/updating Immich albums |
| `--no-stack-edited` | `false` | Do not stack `-edited` photos with their originals |
| `--include-trashed` | `false` | Include items in Trash or marked `trashed: true` |
| `--skip-archived` | `false` | Skip items in Archive or marked `archived: true` |
| `--include-untitled-albums` | `false` | Create albums named `Untitled` / `Untitled(n)` |
| `--override-exif-date` | `false` | Override EXIF capture date with UTC `photoTakenTime` from Takeout JSON |
| `--update-existing-metadata` | `false` | Apply Takeout metadata to assets already present on Immich |
| `--skip-preflight` | `false` | Skip `POST /api/assets/bulk-upload-check` |
| `--device-id` | `google-photos-takeout` | `deviceId` sent to Immich |
| `--insecure` | `false` | Skip TLS certificate verification |
| `--timeout` | `5m0s` | Per-request response & upload-stall timeout (does not cut off active large uploads) |
| `--retries` | `3` | Retry attempts on transient network/5xx/429 errors |
| `--state-file` | `""` | Path to JSON checkpoint file for resuming interrupted runs |
| `--json-report` | `""` | Write detailed JSON summary report to path |
| `--verbose` | `false` | Verbose per-file output |
| `--version` | `false` | Print version and exit |

## How It Works

1. **Pass 1 (Global Scan & Index)**: Walks all archive parts, loads all `.json` sidecars and album metadata files into memory, hashes media files (SHA-1), resolves cross-part sidecar matches, deduplicates copies across year/album folders, and pairs Live Photos and `-edited` stacks. Non-fatal corrupt entries are recorded and skipped without aborting the rest of the scan.
2. **Pass 2 (Upload & Organize)**:
   - Checks `--state-file` (bound to the server URL and user ID) and `POST /api/assets/bulk-upload-check` to skip already-imported assets while keeping their Immich IDs for albums and stacks.
   - Uploads `.zip` / directory assets with direct random access and streams each `.tgz` archive once with bounded per-worker spooling.
   - Links Live Photo still images with their companion videos (on upload or via `PUT /api/assets/{id}`), applies Takeout metadata (`description`, GPS, optional `--override-exif-date`), creates/populates owned Immich albums, and stacks `-edited` variants with their originals.

## Development & Releases

```bash
make check   # gofmt check, go vet, and go test -race
make build   # build ./immich-google-photos-import locally
```

To publish a new GitHub Release with prebuilt cross-platform binaries and SHA-256 checksums:

```bash
make release VERSION=v0.2.0
```

(Or manually: `git tag v0.2.0 && git push origin v0.2.0`.)
