#!/bin/sh
set -eu

if command -v fish >/dev/null 2>&1 && command -v zsh >/dev/null 2>&1; then
  exit 0
fi
case "$(uname -s)" in
  Linux)
    sudo apt-get update
    sudo apt-get install -y --no-install-recommends fish zsh
    ;;
  Darwin)
    if ! command -v fish >/dev/null 2>&1; then
      if [ "$(uname -m)" = x86_64 ]; then
        # Homebrew no longer ships Intel bottles and builds fish's whole
        # toolchain from source, so install the official fish package instead.
        package=$(mktemp -d)/fish.pkg
        curl --fail --location --silent --show-error --retry 3 --output "$package" \
          https://github.com/fish-shell/fish-shell/releases/download/4.9.3/fish-4.9.3.pkg
        echo "fb489929e25e66b8c026a1da8935f68f828134e115a1706f360ed73149b843a9  $package" | shasum -a 256 -c -
        sudo installer -pkg "$package" -target /
        PATH="$PATH:/usr/local/bin"
      else
        brew install fish
      fi
    fi
    command -v zsh >/dev/null 2>&1 || brew install zsh
    ;;
  *) exit 1 ;;
esac
command -v fish
command -v zsh
