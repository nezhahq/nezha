#!/bin/bash

set -euo pipefail

ROOT_DIR="$(realpath "$(dirname "${BASH_SOURCE[0]}")/..")"
TEMPLATES_FILE="$ROOT_DIR/service/singleton/frontend-templates.yaml"

archive_sha256() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | cut -d ' ' -f 1
  else
    shasum -a 256 "$1" | cut -d ' ' -f 1
  fi
}

# The archives are embedded into the official dashboard binary, and most come
# from third-party repositories whose release assets can be replaced after
# publishing. Only embed an archive whose SHA-256 matches the value pinned in
# frontend-templates.yaml (update both with script/update-frontend-template.sh).
download_and_extract() {
  local repository="$1"
  local version="$2"
  local expected_sha256="$3"
  local targetDir="$4"
  local TMP_DIR actual_sha256

  TMP_DIR="$(mktemp -d)"

  echo "Downloading from repository: $repository, version: $version"
  curl -fsSL -o "$TMP_DIR/dist.zip" "$repository/releases/download/$version/dist.zip"

  actual_sha256="$(archive_sha256 "$TMP_DIR/dist.zip")"
  if [[ "$actual_sha256" != "$expected_sha256" ]]; then
    echo "SHA-256 mismatch for $repository $version dist.zip: expected $expected_sha256, got $actual_sha256" >&2
    rm -rf "$TMP_DIR"
    return 1
  fi

  unzip -q "$TMP_DIR/dist.zip" -d "$TMP_DIR"
  [ -e "$targetDir" ] && rm -r "$targetDir"
  mv "$TMP_DIR/dist" "$targetDir"
  rm -rf "$TMP_DIR"
}

templates="$(yq -r '.[] | [.path, .repository, .version, .sha256] | @tsv' "$TEMPLATES_FILE")"

# Validate every entry before downloading anything.
while IFS=$'\t' read -r path repository version sha256; do
  if [[ -z "$path" || -z "$repository" || -z "$version" ]]; then
    echo "frontend template is missing path, repository or version: $path" >&2
    exit 1
  fi
  if [[ ! "$sha256" =~ ^[0-9a-f]{64}$ ]]; then
    echo "frontend template $path must pin the dist.zip sha256 (64 lowercase hex characters)" >&2
    exit 1
  fi
done <<<"$templates"

while IFS=$'\t' read -r path repository version sha256; do
  download_and_extract "$repository" "$version" "$sha256" "$ROOT_DIR/cmd/dashboard/$path"
done <<<"$templates"
