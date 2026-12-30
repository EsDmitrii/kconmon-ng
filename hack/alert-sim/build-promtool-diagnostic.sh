#!/usr/bin/env bash
# Build the control and diagnostic binaries outside the checkout. Never put them on PATH.
set -euo pipefail
if [[ $# != 2 ]]; then
    echo "usage: bash $0 PROMETHEUS_GIT_DIR NEW_OUTPUT_DIR" >&2
    exit 2
fi
revision=09044a3c117f4690a75518ae0ef591a9c7181939 # v0.317.0
export GOENV=off GOWORK=off GOTOOLCHAIN=go1.27.5 GOFLAGS='' CGO_ENABLED=0
export GOOS=linux GOARCH=amd64 GOAMD64=v1
[[ $(go env GOVERSION) == go1.27.5 ]] || { echo 'requires Go 1.27.5' >&2; exit 1; }
mkdir -- "$2"
out=$(cd "$2" && pwd)
go version | tee "$out/toolchain.txt"
mkdir "$out/src"
git -C "$1" archive "$revision" | tar -x -C "$out/src"
cd "$out/src"
file=promql/promqltest/test.go
echo "f2a57e4a5ce65d73f8a77ccbb2003b29bdca6fa04372cc1ae8463b12eaeeebcd  $file" | sha256sum -c -
build() {
    go build -mod=readonly -trimpath -buildvcs=false -tags=netgo,builtinassets -o "$out/$1" ./cmd/promtool
}
build promtool-control
sed -i '2005s/MaxSamples:               10000,/MaxSamples:               20000,/' "$file"
echo "1320c9eafa61459cc4c6499d6d10221f29bacf73e79a7a4c3236a2fbbbb497a6  $file" | sha256sum -c -
build promtool-diagnostic
cd "$out"
sha256sum promtool-control promtool-diagnostic > SHA256SUMS
cat SHA256SUMS
