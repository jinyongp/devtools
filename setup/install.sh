#!/usr/bin/env bash
set -euo pipefail

fail() {
  printf 'Setup Devtools: %s\n' "$1" >&2
  exit 1
}

fetch() {
  curl -q --fail --silent --show-error --location --proto '=https' --proto-redir '=https' \
    --connect-timeout 15 --max-time 120 --retry 2 --retry-max-time 120 "$@"
}

case "$DEVTOOLS_SETUP_OS" in
  Linux) platform=linux ;;
  macOS) platform=darwin ;;
  *) fail 'Unsupported runner OS. Use Linux, macOS, or Windows.' ;;
esac
case "$DEVTOOLS_SETUP_ARCH" in
  X64) arch=amd64 ;;
  ARM64) arch=arm64 ;;
  *) fail 'Unsupported runner architecture. Use X64 or ARM64.' ;;
esac

release_base=https://github.com/jinyongp/devtools/releases
stable_pattern='(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)'
version=${DEVTOOLS_SETUP_VERSION#v}
if [[ "$DEVTOOLS_SETUP_VERSION" == latest ]]; then
  version=$(fetch "$release_base/latest/download/version.txt") || fail 'Cannot resolve the latest stable release.'
  [[ "$version" =~ ^${stable_pattern}$ ]] || fail 'The latest stable release returned an invalid version.'
else
  [[ "$version" =~ ^${stable_pattern}(-[0-9A-Za-z]+([.-][0-9A-Za-z]+)*)?$ ]] || \
    fail 'Use an exact release version such as 0.50.3, or latest.'
fi

archive="devtools_${version}_${platform}_${arch}.tar.gz"
release="$release_base/download/v$version"
work=$(mktemp -d "$RUNNER_TEMP/devtools-setup.XXXXXXXX")
ready=false
trap 'if [[ "$ready" != true ]]; then rm -rf -- "$work"; fi' EXIT
trap 'exit 1' HUP INT TERM

fetch "$release/$archive.sha256" --output "$work/checksum" || fail "Cannot download checksum for $archive. Check the release version and runner platform."
fetch "$release/$archive" --output "$work/package.tar.gz" || fail "Cannot download $archive. Check the release version and runner platform."
read -r expected checksum_name extra < "$work/checksum" || fail "Cannot read checksum for $archive."
[[ "$expected" =~ ^[[:xdigit:]]{64}$ && "$checksum_name" == "$archive" && -z "$extra" ]] || \
  fail "Invalid SHA-256 record for $archive."
if command -v sha256sum >/dev/null 2>&1; then
  actual=$(sha256sum "$work/package.tar.gz")
else
  actual=$(shasum -a 256 "$work/package.tar.gz")
fi
expected=$(printf '%s' "$expected" | tr '[:upper:]' '[:lower:]')
[[ "${actual%% *}" == "$expected" ]] || fail "SHA-256 mismatch for $archive. Retry the setup step to download a fresh copy."

members=$(tar -tzf "$work/package.tar.gz") || fail "Cannot read $archive."
listing=$(tar -tvzf "$work/package.tar.gz") || fail "Cannot inspect $archive."
[[ "$members" == devtools && "$listing" == -* ]] || fail "$archive must contain one regular devtools executable."
mkdir "$work/bin"
tar -xzf "$work/package.tar.gz" -C "$work/bin" devtools
chmod 0755 "$work/bin/devtools"
response=$("$work/bin/devtools" --format json version) || fail "Cannot run the Devtools executable from $archive."
[[ "$response" == *'"ok":true'* && "$response" == *'"version":"'"$version"'"'* ]] || \
  fail "The downloaded executable did not report Devtools $version."
ln -s devtools "$work/bin/dvt"
rm -f "$work/checksum" "$work/package.tar.gz"

printf 'version=%s\n' "$version" >> "$GITHUB_OUTPUT"
printf '%s\n' "$work/bin" >> "$GITHUB_PATH"
ready=true
printf 'Devtools %s ready (%s/%s).\n' "$version" "$platform" "$arch"
