#!/bin/bash
# Build independent consumer projects from packaged AARs, with no source links.
set -euo pipefail
dest=${1:?Pass a fresh destination outside the checkout}
mkdir "$dest"
dest=$(cd "$dest" && pwd)
cd "$(dirname "$0")"
gradle="$PWD/./gradlew"
"$gradle" --max-workers=2 testDebugUnitTest assembleRelease assembleDebug
for variant in release debug; do
    dir="$dest/$variant"
    mkdir "$dir"
    cp -R examples/Orchard/{src,gradle.properties,build.gradle.kts,settings.gradle.kts} "$dir/"
    cp "build/outputs/aar/WendyCamera-$variant.aar" "$dir/WendyCamera.aar"
    for abi in arm64-v8a x86_64; do
        unzip -tq "$dir/WendyCamera.aar" "jni/$abi/libwendy.so"
    done
    if [[ "$variant" == debug ]]; then
        cp contract/Viewer.kt "$dir/src/main/java/example/orchard/"
        mkdir "$dir/src/main/assets"
        cp ../testdata/video/multislice-640x480.h264 "$dir/src/main/assets/test.h264"
    fi
    "$gradle" --max-workers=2 -p "$dir" testDebugUnitTest assembleDebug
done
