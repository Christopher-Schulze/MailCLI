#!/usr/bin/env bash
set -euo pipefail
export LC_ALL=C TZ=UTC

# Packs PARENT/ROOT into a gzip-compressed ustar archive whose bytes depend
# only on content: sorted entries, fixed 1980-01-01 UTC times, root ownership
# without names, normalized modes (0755 directories and EXECUTABLE paths;
# 0644 for every other file, even an executable one) and no gzip name or
# timestamp. Entries other than files and directories are refused.
if [[ "$#" -lt 3 || ! -d "$1/$2" || "$2" == */* || "$3" != /* ]]; then
  printf 'Usage: pack-release-archive.sh PARENT ROOT ABSOLUTE_OUTPUT [EXECUTABLE_PATH...]\n' >&2
  exit 2
fi
PARENT="$1"
ROOT="$2"
OUTPUT="$3"
shift 3
LIST="$(mktemp "${TMPDIR:-/tmp}/mailcli-archive-list.XXXXXXXX")"
trap 'rm -f -- "${LIST}"' EXIT

cd "${PARENT}"
if [[ -n "$(find "${ROOT}" ! -type f ! -type d -print -quit)" ]]; then
  printf 'Release archive input contains an entry that is neither a file nor a directory\n' >&2
  exit 1
fi
find "${ROOT}" -type d -exec chmod 0755 {} +
find "${ROOT}" -type f -exec chmod 0644 {} +
for EXECUTABLE in "$@"; do
  [[ -f "${ROOT}/${EXECUTABLE}" ]] || { printf 'Missing executable archive entry: %s\n' "${EXECUTABLE}" >&2; exit 1; }
  chmod 0755 "${ROOT}/${EXECUTABLE}"
done
find "${ROOT}" -exec touch -h -t 198001010000 {} +
find "${ROOT}" -print | sort >"${LIST}"
COPYFILE_DISABLE=1 tar -c -n -T "${LIST}" --format ustar --uid 0 --gid 0 --uname '' --gname '' \
  --no-acls --no-fflags --no-xattrs --no-mac-metadata -f - | gzip -n -9 >"${OUTPUT}"
