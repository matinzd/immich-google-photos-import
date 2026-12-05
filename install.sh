#!/bin/sh
set -eu

REPO="matinzd/immich-google-photos-import"
BIN="immich-google-photos-import"
TMPDIR_WORK=""

cleanup() {
  if [ -n "$TMPDIR_WORK" ]; then
    rm -rf "$TMPDIR_WORK"
  fi
}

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
  if [ -n "${IGPI_VERSION:-}" ]; then
    case "$IGPI_VERSION" in
      v*) echo "$IGPI_VERSION" ;;
      *)  echo "v${IGPI_VERSION}" ;;
    esac
    return
  fi

  latest_url="$(curl --proto '=https' --tlsv1.2 -fsSLI -o /dev/null -w '%{url_effective}' "https://github.com/${REPO}/releases/latest")"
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
    echo "Error: neither sha256sum nor shasum is installed; refusing to install without checksum verification." >&2
    exit 1
  fi

  if [ "$actual" != "$expected" ]; then
    echo "Checksum verification failed for ${file}!" >&2
    echo "  expected: ${expected}" >&2
    echo "  actual:   ${actual}" >&2
    exit 1
  fi
}

main() {
  os="$(detect_os)"
  arch="$(detect_arch)"
  tag="$(resolve_version)"
  ver="${tag#v}"

  archive="${BIN}_${ver}_${os}_${arch}.tar.gz"
  base_url="https://github.com/${REPO}/releases/download/${tag}"

  TMPDIR_WORK="$(mktemp -d)"
  trap 'cleanup' EXIT
  trap 'cleanup; exit 130' INT
  trap 'cleanup; exit 143' TERM

  echo "Downloading ${BIN} ${tag} (${os}/${arch})..."
  curl --proto '=https' --tlsv1.2 -fsSL "${base_url}/${archive}" -o "${TMPDIR_WORK}/${archive}"
  curl --proto '=https' --tlsv1.2 -fsSL "${base_url}/checksums.txt" -o "${TMPDIR_WORK}/checksums.txt"

  expected_sha="$(awk -v f="$archive" '$2 == f {print $1}' "${TMPDIR_WORK}/checksums.txt")"
  if [ -z "$expected_sha" ]; then
    echo "Could not find checksum for ${archive} in checksums.txt" >&2
    exit 1
  fi
  verify_sha256 "${TMPDIR_WORK}/${archive}" "$expected_sha"

  tar -xzf "${TMPDIR_WORK}/${archive}" -C "${TMPDIR_WORK}"

  if [ -n "${INSTALL_DIR:-}" ]; then
    dest="$INSTALL_DIR"
  elif [ -w "/usr/local/bin" ]; then
    dest="/usr/local/bin"
  else
    dest="${HOME}/.local/bin"
  fi

  mkdir -p "$dest"
  install -m 0755 "${TMPDIR_WORK}/${BIN}" "${dest}/${BIN}"

  echo "Installed ${BIN} ${tag} to ${dest}/${BIN}"
  case ":${PATH}:" in
    *":${dest}:"*) ;;
    *)
      echo "Note: add ${dest} to your PATH to run '${BIN}' directly:"
      echo "  export PATH=\"${dest}:\$PATH\""
      ;;
  esac
}

main "$@"
