#!/bin/sh
# Installs the latest downbeat release.
#   curl -fsSL https://raw.githubusercontent.com/downbeat-hq/cli/main/install.sh | sh
# Settings: DOWNBEAT_VERSION=1.2.3 for a given release, DOWNBEAT_INSTALL_DIR
# for where to put it (default /usr/local/bin when writable, else
# ~/.local/bin).
set -eu

repo=downbeat-hq/cli
os=$(uname -s | tr '[:upper:]' '[:lower:]')
case "$os" in
  linux|darwin|freebsd) ;;
  *) echo "downbeat: no release for $os; on Windows download the zip from https://github.com/$repo/releases" >&2; exit 1 ;;
esac
arch=$(uname -m)
case "$arch" in
  x86_64|amd64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  armv6*|armv7*) arch=arm ;;
  *) echo "downbeat: no release for $arch" >&2; exit 1 ;;
esac

if [ -n "${DOWNBEAT_VERSION:-}" ]; then
  base=https://github.com/$repo/releases/download/v${DOWNBEAT_VERSION#v}
else
  base=https://github.com/$repo/releases/latest/download
fi

dir=${DOWNBEAT_INSTALL_DIR:-}
if [ -z "$dir" ]; then
  if [ -w /usr/local/bin ]; then dir=/usr/local/bin; else dir=$HOME/.local/bin; fi
fi
mkdir -p "$dir"

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
file=downbeat_${os}_${arch}.tar.gz
echo "Downloading $base/$file"
curl -fsSL -o "$tmp/$file" "$base/$file"
curl -fsSL -o "$tmp/SHA256SUMS" "$base/SHA256SUMS"
want=$(grep " $file\$" "$tmp/SHA256SUMS" | cut -d' ' -f1)
if command -v sha256sum >/dev/null 2>&1; then
  got=$(sha256sum "$tmp/$file" | cut -d' ' -f1)
else
  got=$(shasum -a 256 "$tmp/$file" | cut -d' ' -f1)
fi
if [ -z "$want" ] || [ "$want" != "$got" ]; then
  echo "downbeat: checksum mismatch for $file" >&2
  exit 1
fi
tar -xzf "$tmp/$file" -C "$tmp" downbeat
install -m 0755 "$tmp/downbeat" "$dir/downbeat"
echo "Installed $("$dir/downbeat" version) to $dir/downbeat"
case ":$PATH:" in
  *":$dir:"*) ;;
  *) echo "Add $dir to your PATH to run it as downbeat." ;;
esac
