#!/bin/sh
set -eu

REPO="matinzd/immich-google-photos-import"
BIN="immich-google-photos-import"

detect_os() {
  case "$(uname -s)" in
    Darwin) echo "darwin" ;;
    Linux)  echo "linux" ;;
    *)
      echo "Unsupported OS: $(uname -s). Download binaries from https://github.com/${REPO}/releases" >&2
      exit 1
      ;;
  esac
}

detect_arch() {
  case "$(uname -m)" in
    x86_64|amd64)  echo "amd64" ;;
    arm64|aarch64) echo "arm64" ;;
    *)
      echo "Unsupported architecture: $(uname -m)" >&2
      exit 1
      ;;
  esac
}

resolve_version() {
  if [ -n "${VERSION:-}" ]; then
    case "$VERSION" in
      v*) echo "$VERSION" ;;
      *)  echo "v${VERSION}" ;;
    esac
    return
  fi

  latest_url="$(curl -fsSLI -o /dev/null -w '%{url_effective}' "https://github.com/${REPO}/releases/latest")"
  tag="${latest_url##*/}"
  if [ -z "$tag" ] || [ "$tag" = "latest" ] || [ "$tag" = "releases" ]; then
    echo "Could not resolve latest release tag from GitHub. You can install directly with Go:" >&2
    echo "  go install github.com/${REPO}/cmd/${BIN}@latest" >&2
    exit 1
  fi
  echo "$tag"
}

verify_sha256() {
  file="$1"
  expected="$2"
  if command -v sha256sum >/dev/null 2>&1; then
    actual="$(sha256sum "$file" | awk '{print $1}')"
  elif command -v shasum >/dev/null 2>&1; then
    actual="$(shasum -a 256 "$file" | awk '{print $1}')"
  else
    echo "Warning: neither sha256sum nor shasum found; skipping checksum verification." >&2
    return 0
  fi

  if [ "$actual" != "$expected" ]; then
    echo "Checksum verification failed for ${file}!" >&2
    echo "  expected: ${expected}" >&2
    echo "  actual:   ${actual}" >&2
    exit 1
  fi
}

OS="$(detect_os)"
ARCH="$(detect_arch)"
TAG="$(resolve_version)"
VER="${TAG#v}"

ARCHIVE="${BIN}_${VER}_${OS}_${ARCH}.tar.gz"
BASE_URL="https://github.com/${REPO}/releases/download/${TAG}"

TMPDIR_WORK="$(mktemp -d)"
trap 'rm -rf "$TMPDIR_WORK"' EXIT INT TERM

echo "Downloading ${BIN} ${TAG} (${OS}/${ARCH})..."
curl -fsSL "${BASE_URL}/${ARCHIVE}" -o "${TMPDIR_WORK}/${ARCHIVE}"
curl -fsSL "${BASE_URL}/checksums.txt" -o "${TMPDIR_WORK}/checksums.txt"

EXPECTED_SHA="$(awk -v f="$ARCHIVE" '$2 == f {print $1}' "${TMPDIR_WORK}/checksums.txt")"
if [ -z "$EXPECTED_SHA" ]; then
  echo "Could not find checksum for ${ARCHIVE} in checksums.txt" >&2
  exit 1
fi
verify_sha256 "${TMPDIR_WORK}/${ARCHIVE}" "$EXPECTED_SHA"

tar -xzf "${TMPDIR_WORK}/${ARCHIVE}" -C "${TMPDIR_WORK}"

if [ -n "${INSTALL_DIR:-}" ]; then
  DEST="$INSTALL_DIR"
elif [ -w "/usr/local/bin" ]; then
  DEST="/usr/local/bin"
else
  DEST="${HOME}/.local/bin"
fi

mkdir -p "$DEST"
install -m 0755 "${TMPDIR_WORK}/${BIN}" "${DEST}/${BIN}"

echo "Installed ${BIN} ${TAG} to ${DEST}/${BIN}"
case ":${PATH}:" in
  *":${DEST}:"*) ;;
  *)
    echo "Note: add ${DEST} to your PATH to run '${BIN}' directly:"
    echo "  export PATH=\"${DEST}:\$PATH\""
    ;;
esac
