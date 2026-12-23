#!/bin/sh
set -eu
root=$(CDPATH= cd -- "$(dirname -- "$0")/../../.." && pwd)
stage=${1:?usage: prepare.sh /absolute/staging-directory}
case "$stage" in /*) ;; *) echo 'staging directory must be absolute' >&2; exit 1 ;; esac
mkdir -p "$stage"
cd "$root"
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o "$stage/wendy-perception" ./go/cmd/wendy-perception
cp go/apps/perception/Dockerfile go/apps/perception/wendy.json "$stage/"
cp go/apps/perception/requirements.lock "$stage/"
mkdir -p "$stage/media"
cp go/apps/perception/media/*.py "$stage/media/"
mkdir -p "$stage/inference"
cp go/internal/agent/inference/worker.py go/internal/agent/inference/accelerator.py "$stage/inference/"
cp Examples/WendyDataModelApp/wendyframes.py "$stage/"
mkdir -p "$stage/config"
for name in perception media; do
    if [ ! -f "$stage/config/$name.json" ]; then
        cp "go/apps/perception/config/$name.json" "$stage/config/$name.json"
    fi
done
