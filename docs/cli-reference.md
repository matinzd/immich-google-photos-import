# Installation & CLI Reference

## Installation Options

### `go install` (macOS, Linux & Windows)

Requires Go 1.24+:

```bash
go install github.com/matinzd/immich-google-photos-import@latest
```

### Install Script (macOS & Linux)

Downloads the latest prebuilt binary from [GitHub Releases](https://github.com/matinzd/immich-google-photos-import/releases) and verifies its SHA-256 checksum:

```bash
curl -fsSL https://raw.githubusercontent.com/matinzd/immich-google-photos-import/main/install.sh | sh
```

Customize the version or destination directory by passing environment variables to `sh`:

```bash
curl -fsSL https://raw.githubusercontent.com/matinzd/immich-google-photos-import/main/install.sh | \
  IGPI_VERSION=v0.2.0 INSTALL_DIR="$HOME/.local/bin" sh
```

### Prebuilt Binaries

Download the archive for your OS/architecture (`darwin`, `linux`, `windows` × `amd64`, `arm64`) from [Releases](https://github.com/matinzd/immich-google-photos-import/releases), extract it, and place the binary on your `PATH`.

### Build from Source

```bash
git clone https://github.com/matinzd/immich-google-photos-import.git
cd immich-google-photos-import
make build
```

## Usage Examples

```bash
export IMMICH_URL="https://photos.example.com"
export IMMICH_API_KEY="your-immich-api-key"

# Preview without uploading (also works offline without IMMICH_URL/IMMICH_API_KEY)
immich-google-photos-import --dry-run ~/Downloads/takeout-*.zip

# Import multi-part .zip archives with resumable checkpoint
immich-google-photos-import --state-file import-state.json ~/Downloads/takeout-*.zip

# Import multi-part .tgz / .tar.gz archives
immich-google-photos-import --state-file import-state.json ~/Downloads/takeout-*.tgz

# Import a directory containing archive parts (or an already-extracted Takeout folder)
immich-google-photos-import --state-file import-state.json ~/Downloads/google-takeout/

# Override EXIF dates with Takeout photoTakenTime (for photos whose dates were edited in Google Photos)
immich-google-photos-import --override-exif-date --state-file import-state.json ~/Downloads/takeout-*.zip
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
