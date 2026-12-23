#!/bin/bash
# Run the same XCTest consumer on macOS and, optionally, a named simulator.
set -euo pipefail
cd "$(dirname "$0")"
stage=$(mktemp -d)
owned=
cleanup() {
    if [[ -n "$owned" ]]; then
        xcrun simctl delete "$owned"
    fi
    rm -rf "$stage"
}
trap cleanup EXIT
# SIMULATOR_UDID=auto creates a fresh target without touching existing devices.
if [[ "${SIMULATOR_UDID:-}" == auto ]]; then
    owned=$(xcrun simctl create "Orchard-$$" com.apple.CoreSimulator.SimDeviceType.iPhone-16)
    SIMULATOR_UDID=$owned
fi
export PLATFORMS=macosx
if [[ -n "${SIMULATOR_UDID:-}" ]]; then
    PLATFORMS+=" iphonesimulator"
fi
SDK_OUTPUT="$stage/WendyCamera" VIEWER_TAGS=viewerfixture bash build-contract.sh
cp -R Examples/Contract "$stage/"
cp Examples/Viewer/Sources/Viewer/CameraSelection.swift "$stage/Contract/Tests/"
cp ../testdata/video/multislice-640x480.h264 "$stage/Contract/Tests/test.h264"
cd "$stage/Contract"
swift test -j "${GOMAXPROCS:-3}"
if [[ -n "${SIMULATOR_UDID:-}" ]]; then
    xcodebuild -scheme OrchardContract-Package -destination "id=$SIMULATOR_UDID" \
        -derivedDataPath "$stage/Build" -jobs "${GOMAXPROCS:-3}" -parallel-testing-enabled NO test
fi
