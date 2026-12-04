#!/usr/bin/env bash
set -euo pipefail

installer=$1
fixture=$(mktemp -d "$RUNNER_TEMP/check-setup-checksum.XXXXXXXX")
trap 'rm -rf -- "$fixture"' EXIT
mkdir "$fixture/bin"
cat > "$fixture/bin/curl" <<'SH'
#!/bin/sh
set -eu
while [ "$#" -gt 3 ]; do shift; done
case "$1" in
  *.sha256)
    archive=${1##*/}
    printf '%064d  %s\n' 0 "${archive%.sha256}" > "$3"
    ;;
  *) printf 'corrupted download\n' > "$3" ;;
esac
SH
chmod +x "$fixture/bin/curl"
touch "$fixture/path" "$fixture/output"
if PATH="$fixture/bin:$PATH" RUNNER_TEMP="$fixture" GITHUB_PATH="$fixture/path" GITHUB_OUTPUT="$fixture/output" \
    DEVTOOLS_SETUP_OS=Linux DEVTOOLS_SETUP_ARCH=X64 DEVTOOLS_SETUP_VERSION=0.50.3 \
    bash "$installer" > "$fixture/log" 2>&1; then
  echo 'Setup accepted a corrupted download.' >&2
  exit 1
fi
cat "$fixture/log"
grep -F 'SHA-256 mismatch' "$fixture/log"
if [[ -s "$fixture/path" || -s "$fixture/output" || -n "$(find "$fixture" -name 'devtools-setup.*' -print)" ]]; then
  echo 'Failed setup published outputs or left an installation behind.' >&2
  exit 1
fi
