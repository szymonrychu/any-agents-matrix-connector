#!/usr/bin/env bash
# Print the body of the CHANGELOG.md section "## vX.Y.Z" (without the heading).
# Fails when the section is missing or empty. Usage: changelog-section.sh vX.Y.Z [CHANGELOG.md]
set -euo pipefail
tag=${1:?usage: changelog-section.sh vX.Y.Z [file]}
file=${2:-CHANGELOG.md}
body=$(awk -v h="## $tag" '
  $0 == h || index($0, h " ") == 1 { on = 1; next }
  on && /^## / { exit }
  on { print }
' "$file")
if [ -z "$(printf '%s' "$body" | tr -d '[:space:]')" ]; then
  echo "no CHANGELOG section '## $tag' in $file" >&2
  exit 1
fi
printf '%s\n' "$body"
