#!/bin/sh
# Builds release archives of downbeat for every platform into dist/, with
# SHA256SUMS. Usage: ./build-release.sh 1.2.3
set -eu
version=${1:?usage: build-release.sh VERSION}
rm -rf dist && mkdir -p dist
for target in linux/amd64 linux/arm64 linux/arm darwin/amd64 darwin/arm64 windows/amd64 windows/arm64 freebsd/amd64; do
  os=${target%/*}
  arch=${target#*/}
  name=downbeat_${os}_${arch}
  dir=$(mktemp -d)
  exe=downbeat
  [ "$os" = windows ] && exe=downbeat.exe
  CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath \
    -ldflags "-s -w -X github.com/downbeat-hq/cli/internal/cli.Version=$version" \
    -o "$dir/$exe" ./cmd/downbeat
  cp LICENSE README.md "$dir/"
  if [ "$os" = windows ]; then
    (cd "$dir" && zip -q "$OLDPWD/dist/$name.zip" "$exe" LICENSE README.md)
  else
    tar -C "$dir" -czf "dist/$name.tar.gz" "$exe" LICENSE README.md
  fi
  rm -rf "$dir"
done
(cd dist && sha256sum -- * > SHA256SUMS)
ls -l dist
