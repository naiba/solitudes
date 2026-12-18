#!/usr/bin/env bash
# Installs the pinned GoToSocial release used by TestFediverseInteropWithGoToSocial
# and prints the binary path. Usage: GOTOSOCIAL_BIN=$(e2e/fediverse/install-gotosocial.sh)
set -euo pipefail

version="0.22.6"
case "$(uname -m)" in
  x86_64) arch="amd64"; checksum="a5a587fe04a6b24fa41409c5630a8580103a2b01f4056167fa6465a8f329c88b" ;;
  aarch64 | arm64) arch="arm64"; checksum="949e6b4fca26530308774c3cf27f359ef6a0c7889d340886e702cb5fb36534ca" ;;
  *) echo "unsupported architecture: $(uname -m)" >&2; exit 1 ;;
esac

cache_root="$HOME/.cache"
if [ -n "${GOTOSOCIAL_CACHE_DIR:-}" ]; then cache_root="$GOTOSOCIAL_CACHE_DIR"; fi
install_dir="$cache_root/gotosocial-$version-$arch"
if [ ! -x "$install_dir/gotosocial" ]; then
  mkdir -p "$install_dir"
  archive="$install_dir/gotosocial.tar.gz"
  curl -fsSL -o "$archive" "https://codeberg.org/superseriousbusiness/gotosocial/releases/download/v$version/gotosocial_$version""_linux_$arch.tar.gz"
  echo "$checksum  $archive" | sha256sum -c - >&2
  tar -xzf "$archive" -C "$install_dir"
fi
echo "$install_dir/gotosocial"
