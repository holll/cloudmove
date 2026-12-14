#!/usr/bin/env bash
# Run at the repository root on Linux; builds one target into dist/.
set -euo pipefail
version=${1:?usage: package.sh <dev|vX.Y.Z> <linux|darwin|windows> <amd64|arm64>}
os=${2:?missing GOOS}
arch=${3:?missing GOARCH}
if [[ $version != dev && ! $version =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]]; then
  echo 'Expected a stable tag like v0.1.0' >&2; exit 1
fi
[[ $os =~ ^(linux|darwin|windows)$ && $arch =~ ^(amd64|arm64)$ ]] || exit 1
mkdir -p dist
name="cloudmove_${version}_${os}_${arch}"
bin=cloudmove
if [[ $os == windows ]]; then bin+=.exe; fi
host="$(go env GOHOSTOS)/$(go env GOHOSTARCH)"
export GOOS=$os GOARCH=$arch CGO_ENABLED=0 GOWORK=off
stage=$(mktemp -d "dist/.${name}.XXXXXXXX")
go build -mod=readonly -trimpath -buildvcs=false -ldflags "-s -w -X main.version=$version" -o "$stage/$bin" ./cmd/cloudmove
if [[ $os/$arch == "$host" ]]; then
  [[ $("$stage/$bin" version) == "cloudmove $version" ]]
  "$stage/$bin" --help
fi
# Collect licenses from exactly the modules linked on this target.
go list -mod=readonly -deps -f '{{with .Module}}{{if not .Main}}{{.Path}}@{{.Version}} {{.Dir}}{{end}}{{end}}' ./cmd/cloudmove | sort -u > "$stage/modules"
{
  printf 'Go standard library\n\n'
  cat "$(go env GOROOT)/LICENSE"
  while read -r module dir; do
    [[ -n $module ]] || continue
    found=0
    for license in "$dir"/{LICENSE*,COPYING*,NOTICE*}; do
      [[ -f $license ]] || continue
      printf '\n\n---- %s / %s ----\n\n' "$module" "${license##*/}"
      cat "$license"
      found=1
    done
    if [[ $found != 1 ]]; then echo "Missing license: $module" >&2; exit 1; fi
  done < "$stage/modules"
} > "$stage/THIRD_PARTY_NOTICES.txt"
if [[ $os == windows ]]; then
  python3 -m zipfile -c "dist/$name.zip" "$stage/$bin" README.md LICENSE "$stage/THIRD_PARTY_NOTICES.txt"
else
  tar -czf "dist/$name.tar.gz" README.md LICENSE -C "$stage" "$bin" THIRD_PARTY_NOTICES.txt
fi
# Only delete this invocation's known staging files, never user output.
[[ $(realpath "$stage") == "$(pwd -P)/dist/.${name}."???????? ]]
rm -- "$stage/$bin" "$stage/modules" "$stage/THIRD_PARTY_NOTICES.txt"
rmdir -- "$stage"
