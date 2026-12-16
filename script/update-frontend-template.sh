#!/bin/bash
# Usage: script/update-frontend-template.sh <path> <version>
# Example: script/update-frontend-template.sh admin-dist v2.11.0
#
# Points a built-in frontend in service/singleton/frontend-templates.yaml at a
# new release and pins the SHA-256 of its dist.zip, which
# script/fetch-frontends.sh verifies before embedding the archive.

set -euo pipefail

if [[ $# -ne 2 ]]; then
  echo "usage: $0 <path> <version>" >&2
  exit 2
fi
template_path="$1"
version="$2"

ROOT_DIR="$(realpath "$(dirname "${BASH_SOURCE[0]}")/..")"
TEMPLATES_FILE="$ROOT_DIR/service/singleton/frontend-templates.yaml"

archive_sha256() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | cut -d ' ' -f 1
  else
    shasum -a 256 "$1" | cut -d ' ' -f 1
  fi
}

repository="$(awk -v target="$template_path" '
  /^- path: / { in_block = ($0 == "- path: \"" target "\"") }
  in_block && /^  repository: / { value = $0; sub(/^  repository: "/, "", value); sub(/"$/, "", value); print value; exit }
' "$TEMPLATES_FILE")"
if [[ -z "$repository" ]]; then
  echo "no frontend template with path \"$template_path\" in $TEMPLATES_FILE" >&2
  exit 1
fi

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

echo "Downloading $repository $version dist.zip"
curl -fsSL -o "$TMP_DIR/dist.zip" "$repository/releases/download/$version/dist.zip"
sha256="$(archive_sha256 "$TMP_DIR/dist.zip")"

# GitHub records a digest for each release asset; when it is available it must
# agree with what we downloaded.
if [[ "$repository" == https://github.com/* ]]; then
  api_digest="$(curl -fsSL "https://api.github.com/repos/${repository#https://github.com/}/releases/tags/$version" |
    tr -d '\n' | grep -o '"name": *"dist.zip"[^}]*"digest": *"sha256:[0-9a-f]*"' | grep -o 'sha256:[0-9a-f]*' || true)"
  if [[ -n "$api_digest" && "$api_digest" != "sha256:$sha256" ]]; then
    echo "downloaded dist.zip sha256:$sha256 does not match the release digest $api_digest" >&2
    exit 1
  fi
fi

awk -v target="$template_path" -v version="$version" -v sha256="$sha256" '
  function flush_sha256() {
    if (in_block && !wrote_sha256) { print "  sha256: \"" sha256 "\""; wrote_sha256 = 1 }
  }
  /^- path: / { if (in_block) flush_sha256(); in_block = ($0 == "- path: \"" target "\""); wrote_sha256 = 0 }
  in_block && /^  version: / { print "  version: \"" version "\""; next }
  in_block && /^  sha256: / { print "  sha256: \"" sha256 "\""; wrote_sha256 = 1; next }
  in_block && /^  (is_admin|is_official): / { flush_sha256() }
  { print }
  END { flush_sha256() }
' "$TEMPLATES_FILE" >"$TMP_DIR/frontend-templates.yaml"
cat "$TMP_DIR/frontend-templates.yaml" >"$TEMPLATES_FILE"

echo "Updated $template_path to $version (dist.zip sha256 $sha256)"
