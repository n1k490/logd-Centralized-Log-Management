#!/bin/bash
# აწყობს პაკეტს: dist/logd-linux-amd64.tar.gz
set -euo pipefail
cd "$(dirname "$0")/.."
v=$(sed -n 's/^var version = "\(.*\)"$/\1/p' main.go)
name=logd-$v out=${1:-dist}
go=$(sed -n 's/^go_ver=\([0-9.]*\).*/\1/p' pack/install.sh)
if [ "$(go env GOVERSION)" != "go$go" ]; then echo "install.sh-ში Go $go წერია, აქ კი $(go env GOVERSION) არის" >&2; exit 1; fi
go vet ./...
go test ./...
rm -rf "${out:?}/$name"
mkdir -p "$out/$name/src"
cp -r pack/{install.sh,etc,clients,scripts,zabbix} "$out/$name/"
sed "s/@VERSION@/$v/g; s/@GO@/$go/g" pack/README.md >"$out/$name/README.md"
cp -r go.mod ./*.go internal web pack "$out/$name/src/"
# პაკეტში მზა ფაილი არ დევს, მხოლოდ მისი ჰეში: install.sh იმავე ფაილს უნდა აწყობდეს
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false -ldflags '-s -w' -o "$out/logd" .
sed -i "s/@SUM@/$(sha256sum <"$out/logd" | cut -d' ' -f1)/" "$out/$name/install.sh"
tar -C "$out" --owner=0 --group=0 --sort=name -czf "$out/logd-linux-amd64.tar.gz" "$name"
ls -lh "$out/logd-linux-amd64.tar.gz"
