#!/usr/bin/env bash
# release-build.sh: build the release binaries and the checksums the plugin pins.
#
# Builds cmd/agent-jobs for linux and darwin, amd64 and arm64, as static binaries (no cgo) that are
# reproducible: the bytes depend only on the source tree, the version string and the Go toolchain
# (no build paths, no build id, no VCS state, no environment-specific flags). Writes
#   <out>/agent-jobs-<version>-<os>-<arch>   the files to attach to the GitHub release <version>
#   release/checksums.json                   version, toolchain and per platform: file, size, sha256
# The plugin ships release/checksums.json; scripts/plugin-bootstrap.sh installs only a download
# that matches it. This script uploads nothing and creates no tag.
#
# Usage: scripts/release-build.sh [--version V] [--out DIR] [--checksums FILE] [--platforms "os/arch ..."]
#        scripts/release-build.sh --verify [--checksums FILE] [--platforms "os/arch ..."]
#   --version    version to stamp (default: git describe --tags --always --dirty, as install-linux.sh)
#   --out        directory for the binaries (default: release/dist, ignored by git)
#   --checksums  checksums file to write, or to check with --verify (default: release/checksums.json)
#   --platforms  subset to build (default: all four)
#   --verify     rebuild the pinned version in a temporary directory and compare with the checksums
#                file; changes nothing. Exit 1 when they differ, 2 when the toolchain is another one.
# Relative paths are taken from the caller's directory.
set -euo pipefail

VERSION=""
OUT=""
CHECKSUMS=""
PLATFORMS="darwin/amd64 darwin/arm64 linux/amd64 linux/arm64"
VERIFY=0

usage() {
  echo "usage: release-build.sh [--verify] [--version V] [--out DIR] [--checksums FILE] [--platforms \"os/arch ...\"]" >&2
  exit 2
}

while [ $# -gt 0 ]; do
  case "$1" in
    --verify)
      VERIFY=1
      shift
      ;;
    --version | --out | --checksums | --platforms)
      if [ $# -lt 2 ]; then usage; fi
      case "$1" in
        --version) VERSION="$2" ;;
        --out) OUT="$2" ;;
        --checksums) CHECKSUMS="$2" ;;
        --platforms) PLATFORMS="$2" ;;
      esac
      shift 2
      ;;
    *) usage ;;
  esac
done

absolute() {
  case "$1" in
    /*) printf '%s\n' "$1" ;;
    *) printf '%s\n' "$PWD/$1" ;;
  esac
}

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
if [ -n "$OUT" ]; then OUT="$(absolute "$OUT")"; else OUT="$REPO_ROOT/release/dist"; fi
if [ -n "$CHECKSUMS" ]; then CHECKSUMS="$(absolute "$CHECKSUMS")"; else CHECKSUMS="$REPO_ROOT/release/checksums.json"; fi
cd "$REPO_ROOT"

if ! command -v go >/dev/null 2>&1; then
  echo "release-build: go not found" >&2
  exit 2
fi
# Never another toolchain than the installed one: its version is part of the result.
export GOTOOLCHAIN=local
GO_VERSION="$(GOENV=off go env GOVERSION)"

# json_value KEY FILE: the first string value of KEY in a checksums file.
json_value() {
  sed -n 's/.*"'"$1"'": "\([^"]*\)".*/\1/p' "$2" | head -n 1
}

TMP=""
cleanup() {
  if [ -n "$TMP" ] && [ -d "$TMP" ]; then rm -r "$TMP"; fi
}
trap cleanup EXIT

if [ "$VERIFY" = 1 ]; then
  if [ ! -f "$CHECKSUMS" ]; then
    echo "release-build: no checksums file to verify: $CHECKSUMS" >&2
    exit 2
  fi
  if [ -n "$VERSION" ]; then
    echo "release-build: --verify takes the version from the checksums file" >&2
    exit 2
  fi
  VERSION="$(json_value version "$CHECKSUMS")"
  pinned_go="$(json_value go "$CHECKSUMS")"
  if [ "$pinned_go" != "$GO_VERSION" ]; then
    echo "release-build: $CHECKSUMS was built with ${pinned_go:-an unknown toolchain}, this machine has $GO_VERSION; cannot compare" >&2
    exit 2
  fi
  TMP="$(mktemp -d "${TMPDIR:-/tmp}/release-build.XXXXXX")"
  OUT="$TMP/dist"
  TARGET="$TMP/checksums.json"
else
  if [ -z "$VERSION" ]; then
    VERSION="$(git describe --tags --always --dirty 2>/dev/null || true)"
  fi
  TARGET="$CHECKSUMS"
fi

# The same rule as plugin-bootstrap.sh: a version it would refuse is never built or pinned.
if [[ ! "$VERSION" =~ ^[0-9A-Za-z][0-9A-Za-z.+-]*$ ]]; then
  echo "release-build: bad or missing version '$VERSION' (letters, digits, '.', '+', '-'; pass --version)" >&2
  exit 2
fi

sha256_of() {
  local out
  if command -v sha256sum >/dev/null 2>&1; then
    out="$(sha256sum <"$1")"
  else
    out="$(shasum -a 256 <"$1")"
  fi
  printf '%s\n' "${out%% *}"
}

echo "release-build: version $VERSION, $GO_VERSION, platforms: $PLATFORMS"
mkdir -p "$OUT"
entries=""
for platform in $PLATFORMS; do
  case "$platform" in
    linux/amd64 | linux/arm64 | darwin/amd64 | darwin/arm64) ;;
    *)
      echo "release-build: unsupported platform '$platform'" >&2
      exit 2
      ;;
  esac
  goos="${platform%/*}"
  goarch="${platform#*/}"
  file="agent-jobs-$VERSION-$goos-$goarch"
  echo "  building $file"
  # No go env file, no GOFLAGS, no experiments, default CPU levels: nothing from this machine's
  # configuration (build tags with test hooks included) reaches the binary.
  CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" GOENV=off GOFLAGS='' GOEXPERIMENT='' GOAMD64=v1 GOARM64=v8.0 \
    go build -trimpath -buildvcs=false -ldflags "-s -w -buildid= -X main.version=$VERSION" \
    -o "$OUT/$file" ./cmd/agent-jobs
  if go version -m "$OUT/$file" | grep -E '^[[:space:]]+build[[:space:]]+-tags=' >/dev/null; then
    echo "release-build: $file has build tags (test hooks); refusing to release it" >&2
    exit 1
  fi
  size="$(wc -c <"$OUT/$file")"
  size=$((size + 0))
  sha="$(sha256_of "$OUT/$file")"
  if [ -n "$entries" ]; then entries="$entries,"$'\n'; fi
  entries="$entries    {\"platform\": \"$goos-$goarch\", \"file\": \"$file\", \"size\": $size, \"sha256\": \"$sha\"}"
done

# One file entry per line: plugin-bootstrap.sh reads this layout without a JSON parser.
mkdir -p "$(dirname "$TARGET")"
printf '{\n  "version": "%s",\n  "go": "%s",\n  "files": [\n%s\n  ]\n}\n' "$VERSION" "$GO_VERSION" "$entries" >"$TARGET.tmp"
mv "$TARGET.tmp" "$TARGET"

if [ "$VERIFY" = 1 ]; then
  if cmp -s "$TARGET" "$CHECKSUMS"; then
    echo "release-build: verified, a rebuild of $VERSION matches $CHECKSUMS"
    exit 0
  fi
  echo "release-build: MISMATCH, a rebuild of $VERSION differs from $CHECKSUMS (- pinned, + rebuilt):" >&2
  diff -u "$CHECKSUMS" "$TARGET" >&2 || true
  exit 1
fi
echo "release-build: wrote $TARGET"
echo "release-build: binaries are in $OUT"
