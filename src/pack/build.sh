#!/bin/bash
# აწყობს პაკეტს: dist/logd-linux-amd64.tar.gz
set -euo pipefail
cd "$(dirname "$0")/.."
v=$(sed -n 's/^var version = "\(.*\)"$/\1/p' main.go)
name=logd-$v out=${1:-dist}
go vet ./...
go test ./...
rm -rf "${out:?}/$name"
mkdir -p "$out/$name/src"
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o "$out/$name/logd" .
cp -r pack/{install.sh,etc,clients,scripts,zabbix} "$out/$name/"
sed "s/@VERSION@/$v/g" pack/README.md >"$out/$name/README.md"
cp -r go.mod ./*.go internal web pack "$out/$name/src/"
tar -C "$out" --owner=0 --group=0 --sort=name -czf "$out/logd-linux-amd64.tar.gz" "$name"
ls -lh "$out/logd-linux-amd64.tar.gz"
