#!/bin/sh
# Build aflow for every supported platform.
#
#   scripts/build-release.sh <version> [output-dir]
#
# Writes one archive per platform (aflow, README.md, LICENSE) plus
# checksums.txt into the output directory (default: dist). Used by the
# release workflow; safe to run locally.
set -eu

version="${1:?usage: scripts/build-release.sh <version> [output-dir]}"
version="${version#v}"
out="${2:-dist}"
targets="linux/amd64 linux/arm64 darwin/amd64 darwin/arm64"

cd "$(dirname "$0")/.."
mkdir -p "$out"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

for target in $targets; do
  os="${target%/*}"
  arch="${target#*/}"
  name="aflow_${version}_${os}_${arch}"
  mkdir -p "$work/$name"
  GOOS="$os" GOARCH="$arch" CGO_ENABLED=0 \
    go build -trimpath -ldflags "-s -w -X main.version=${version}" -o "$work/$name/aflow" .
  cp README.md LICENSE "$work/$name/"
  tar -C "$work" -czf "$out/$name.tar.gz" "$name"
  echo "built $out/$name.tar.gz"
done

cd "$out"
if command -v sha256sum >/dev/null 2>&1; then
  sha256sum aflow_*.tar.gz > checksums.txt
else
  shasum -a 256 aflow_*.tar.gz > checksums.txt
fi
echo "wrote $out/checksums.txt"
