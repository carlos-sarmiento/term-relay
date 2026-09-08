#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."

version=$(tr -d '[:space:]' < VERSION)
mkdir -p dist
for arch in amd64 arm64; do
    stage="dist/stage-linux-${arch}"
    mkdir -p "$stage"
    CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath \
        -ldflags "-s -w -X main.version=${version}" \
        -o "$stage/term-relay" ./cmd/term-relay
    cp LICENSE README.md VERSION "$stage/"
    cp -R deployment "$stage/"
    cp -R web/public/assets/licenses "$stage/"
    tar -czf "dist/term-relay_${version}_linux_${arch}.tar.gz" -C "$stage" \
        term-relay LICENSE README.md VERSION deployment licenses
done
cd dist
sha256sum "term-relay_${version}_linux_amd64.tar.gz" \
    "term-relay_${version}_linux_arm64.tar.gz" > SHA256SUMS
