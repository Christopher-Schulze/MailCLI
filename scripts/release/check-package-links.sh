#!/usr/bin/env bash
set -euo pipefail

# Every relative Markdown link in a packaged README.md must resolve to a path
# inside the unpacked package; absolute URLs and in-page anchors are exempt.
if [[ "$#" != 1 || ! -d "$1" || ! -f "$1/README.md" ]]; then
  printf 'Usage: check-package-links.sh PACKAGE_DIRECTORY (containing README.md)\n' >&2
  exit 2
fi
PACKAGE="$1"
STATUS=0
while IFS= read -r TARGET; do
  case "${TARGET}" in
    http://* | https://* | mailto:* | '#'*) continue ;;
  esac
  FILE="${TARGET%%#*}"
  if [[ "${FILE}" == /* || "/${FILE}/" == */../* || ! -e "${PACKAGE}/${FILE}" ]]; then
    printf 'Packaged README link does not resolve inside the package: %s\n' "${TARGET}" >&2
    STATUS=1
  fi
done < <(grep -oE '\]\([^)[:space:]]+\)' "${PACKAGE}/README.md" | sed -E 's/^\]\((.*)\)$/\1/')
exit "${STATUS}"
