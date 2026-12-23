#!/bin/sh
set -eu
root=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)
stage=${1:?usage: prepare.sh /absolute/staging-directory}
case "$stage" in /*) ;; *) echo 'staging directory must be absolute' >&2; exit 1 ;; esac
case "$stage/" in "$root/"*) echo 'keep staged binaries outside the repository' >&2; exit 1 ;; esac
mkdir -p "$stage/house" "$stage/wendy_learning"
cd "$root"
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o "$stage/house-agent" ./go/simulator/house-agent
if [ -n "${WENDY_LINUX_ARM64_CLI:-}" ]; then
    cp "$WENDY_LINUX_ARM64_CLI" "$stage/wendy"
elif [ ! -x "$stage/wendy" ]; then
    docker run --rm --platform linux/arm64 -v "$root:/src:ro" -v "$stage:/out" -w /src \
        golang:1.27.4-bookworm sh -c 'apt-get update -qq && apt-get install -y -qq libusb-1.0-0-dev pkg-config >/dev/null && CGO_ENABLED=1 go build -trimpath -o /out/wendy ./go/cmd/wendy'
fi
go run ./go/apps/learning/schema > "$stage/recording.desc"
cp Examples/AutonomousHouse/Dockerfile Examples/AutonomousHouse/wendy.json "$stage/"
cp Examples/AutonomousHouse/house/*.py "$stage/house/"
cp go/apps/learning/requirements.txt "$stage/"
cp go/apps/learning/wendy_learning/*.py "$stage/wendy_learning/"
cp go/simulator/g1/tools/camera_runtime.py go/simulator/g1/tools/camera_scorer.py "$stage/"
cp go/simulator/tasks/site_archive.py "$stage/"
mkdir -p "$stage/native"
cp go/internal/twinvision/native/SiteLocalization.cpp go/internal/twinvision/native/SiteLocalization.h go/internal/twinvision/native/ReferenceAtlas.inc go/internal/twinvision/native/ReferenceMatching.inc "$stage/native/"
cp Examples/AutonomousHouse/native/HouseLocalization.cpp "$stage/native/"
mkdir -p "$stage/camera-model"
if [ -n "${HOUSE_CAMERA_MODEL:-}" ]; then
    cp "$HOUSE_CAMERA_MODEL/runtime.json" "$HOUSE_CAMERA_MODEL/runtime.npz" "$HOUSE_CAMERA_MODEL/bank.npz" "$HOUSE_CAMERA_MODEL/report.json" "$stage/camera-model/"
    for name in site-scene.json source.wendysite; do
        if [ -f "$HOUSE_CAMERA_MODEL/$name" ]; then
            cp "$HOUSE_CAMERA_MODEL/$name" "$stage/camera-model/"
        else
            rm -f "$stage/camera-model/$name"
        fi
    done
fi
