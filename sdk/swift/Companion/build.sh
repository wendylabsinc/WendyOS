#!/bin/bash
# Produce a relocatable SwiftPM package for arm64 iOS, Simulator and Mac clients.
set -euo pipefail
: "${1:?usage: build.sh NEW_PACKAGE_DIRECTORY}"
mkdir -p "$(dirname "$1")"
destination="$(cd "$(dirname "$1")" && pwd)/$(basename "$1")"
if [[ -e "$destination" || -L "$destination" ]]; then
    echo "Choose an unused package directory: $destination" >&2
    exit 1
fi
cd "$(dirname "$0")"
work=$(mktemp -d "$(dirname "$destination")/.companion.XXXXXXXX")
trap 'rm -rf "$work"' EXIT
package="$work/WendyKit"
mkdir -p "$package"
bash build-slice.sh iphoneos "$work" &
device=$!
bash build-slice.sh iphonesimulator "$work" &
simulator=$!
bash build-slice.sh macosx "$work" &
mac=$!
# Always reap all producers before cleaning their shared staging directory.
status=0
wait "$device" || status=$?
wait "$simulator" || status=$?
wait "$mac" || status=$?
if [[ $status != 0 ]]; then exit "$status"; fi
for name in WendyHost WendyPlayback WendyKit WendyUI WendySites; do
    frameworks=(-framework "$work/iphoneos/$name.framework")
    if [[ "$name" != WendyUI && "$name" != WendySites ]]; then frameworks+=(-framework "$work/macosx/$name.framework"); fi
    xcodebuild -create-xcframework "${frameworks[@]}" \
        -framework "$work/iphonesimulator/$name.framework" -output "$package/$name.xcframework"
done
bash build-tunnel.sh "$package"
cp ../../../LICENSE "$package/"
cp Package.swift.in "$package/Package.swift"
resources="$package/Sources/WendyResources"
mkdir -p "$resources/Notices"
cp ../../../apps/apple/Resources/Notices/{OpenCV,Carotene,mcap,go-sqlite3}-LICENSE.txt "$resources/Notices/"
cat > "$resources/Notices.swift" <<'SWIFT'
import Foundation

/// Third-party acknowledgements for the libraries linked into the companion.
public enum WendyNotices {
    public static var directory: URL? { Bundle.module.url(forResource: "Notices", withExtension: nil) }
}
SWIFT
git rev-parse HEAD > "$package/REVISION"
bash check.sh "$package"
(
    cd "$package"
    swift package --scratch-path "$work/package-scratch" dump-package >/dev/null
    find . -type f ! -name SHA256SUMS -print | LC_ALL=C sort | while IFS= read -r path; do
        shasum -a 256 "$path"
    done > SHA256SUMS
)
mv "$package" "$destination"
