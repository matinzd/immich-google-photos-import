# Contributing & Releases

## Prerequisites

- Go 1.24+ (zero external dependencies)

## Common Commands

```bash
make help    # List all targets
make fmt     # Format Go files
make check   # Verify gofmt, go vet, and go test -race -count=1 ./...
make build   # Build ./immich-google-photos-import locally
make install # Install to GOPATH/bin
make dist    # Build all 6 cross-platform release archives into dist/
make clean   # Remove local binary and dist/
```

## Cutting a Release

Pushing a semver `v*` tag triggers [.github/workflows/release.yml](.github/workflows/release.yml), which runs `make check`, builds cross-platform archives (`darwin`, `linux`, `windows` × `amd64`, `arm64`) with SHA-256 `checksums.txt`, and publishes a GitHub Release:

```bash
make release VERSION=v0.2.1
```

(Or manually: `git tag -a v0.2.1 -m "Release v0.2.1" && git push origin main v0.2.1`.)
