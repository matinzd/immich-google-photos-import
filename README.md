# immich-google-photos-import

A zero-dependency Go CLI tool that imports multi-part **Google Photos Takeout** exports (`.zip`, `.tgz`, `.tar.gz`, or extracted folders) directly into [Immich](https://immich.app/) without extracting archives to disk.

## Highlights

- **Multi-part `.zip`, `.tgz`, `.tar.gz` & folders**: Handles cross-part sidecars, albums, duplicates, and Live Photos in a single pass with bounded memory.
- **Google Takeout metadata accuracy**: Matches `.supplemental-metadata.json`, truncated 46–51 char filenames, shifted `(1)` duplicate counters, localized roots/albums, and `-edited` variants.
- **Deduplication**: SHA-1 dedup across folders/parts plus Immich `bulk-upload-check` so existing assets aren't re-uploaded while still joining their albums.
- **Full organization**: Preserves descriptions, GPS, favorites, archive status, albums, Live Photos, and `-edited` photo stacks.
- **Safe & resumable**: Supports `--dry-run`, atomic server/user-bound `--state-file` checkpoints, retries, and graceful `Ctrl-C`.

## Install

```bash
# With Go 1.24+ (macOS, Linux, Windows)
go install github.com/matinzd/immich-google-photos-import@latest

# Or prebuilt binary installer (macOS, Linux)
curl -fsSL https://raw.githubusercontent.com/matinzd/immich-google-photos-import/main/install.sh | sh
```

See [docs/cli-reference.md](docs/cli-reference.md) for prebuilt [GitHub Releases](https://github.com/matinzd/immich-google-photos-import/releases) binaries, custom install options, and building from source.

## Quick Start

```bash
export IMMICH_URL="https://photos.example.com"
export IMMICH_API_KEY="your-immich-api-key"

# Preview the import plan without modifying Immich
immich-google-photos-import --dry-run ~/Downloads/takeout-*.zip

# Import all Takeout parts (works with .zip, .tgz, .tar.gz, or a folder of parts)
immich-google-photos-import --state-file import-state.json ~/Downloads/takeout-*.zip
```

## Documentation

- [Requesting Google Photos Data & Immich API Keys](docs/google-takeout.md)
- [Installation, Usage Examples & Full Flag Reference](docs/cli-reference.md)
- [How It Works (Two-Pass Architecture & Edge Cases)](docs/architecture.md)
- [Development, Testing & Releases](CONTRIBUTING.md)
