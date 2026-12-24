#!/bin/bash
# Build one architecture in a private directory. Only textual Swift interfaces
# go into the frameworks, keeping private bridge modules on the build machine.
set -euo pipefail
# shellcheck source=sdk/swift/Companion/framework.sh
source "$(dirname "$0")/framework.sh"
cd "$(dirname "$0")/../../.."
sdk=$1
work=$2
app="$PWD/apps/apple"
out="$work/$sdk"
mkdir -p "$out"
if [[ "$sdk" == macosx ]]; then
    target=arm64-apple-macos15.0
    SDKROOT=$(xcrun --sdk macosx --show-sdk-path) MACOSX_DEPLOYMENT_TARGET=15.0 \
        CC="$(xcrun --sdk macosx --find clang) -target $target" \
        CGO_CFLAGS="-O2 -mmacosx-version-min=15.0" CGO_CXXFLAGS="-O2 -mmacosx-version-min=15.0" \
        GOOS=darwin GOARCH=arm64 CGO_ENABLED=1 go build -tags wendy_sdk -trimpath -ldflags=-w \
        -buildmode=c-archive -o "$out/libwendydesktop.a" ./go/internal/native/apple
else
    target=arm64-apple-ios18.0
    if [[ "$sdk" == iphonesimulator ]]; then target+=-simulator; fi
    export PLATFORM_NAME="$sdk" SRCROOT="$app"
    WENDY_HOST_BUILD_DIR="$work" GOFLAGS="${GOFLAGS:-} -trimpath -ldflags=-w" bash "$app/Scripts/build-ios-go.sh"
    bash "$app/Scripts/build-vision.sh"
    cv="$app/Build/VisualRecognition/$sdk-ios18/install"
    xcrun --sdk "$sdk" clang++ -target "$target" -std=c++17 -Os -I "$cv/include/opencv4" \
        -c go/internal/twinvision/native/SiteLocalization.cpp -o "$out/SiteLocalization.o"
fi
cp -R sdk/swift/Host/Sources/CWendyHost/include "$out/"
cp sdk/bridge/WendyNative.h go/internal/twinvision/native/SiteLocalization.h "$out/"
cat > "$out/module.modulemap" <<'MAP'
module CWendyHost {
    header "WendyNative.h"
    header "include/WendyHost.h"
    link framework "AVFoundation"
    link framework "AudioToolbox"
    link framework "CoreBluetooth"
    link framework "SystemConfiguration"
    link framework "Security"
    link framework "CoreFoundation"
    link "resolv"
    export *
}
module CWendyVision {
    header "SiteLocalization.h"
    link "c++"
    link "z"
    export *
}
MAP

if [[ "$sdk" == macosx ]]; then
    sed -i '' '/link framework "Security"/a\
    link framework "IOKit"\
    link framework "DiskArbitration"\
    link framework "CoreAudio"
' "$out/module.modulemap"
fi

compile() {
    local name=$1
    shift
    xcrun --sdk "$sdk" swiftc -swift-version 6 -target "$target" -parse-as-library \
        -whole-module-optimization -Osize -enable-library-evolution -I "$out" \
        -module-name "$name" -emit-module-path "$out/$name.swiftmodule" \
        -emit-module-interface-path "$out/$name.swiftinterface" -emit-object -o "$out/$name.o" "$@"
}

compile WendyHost -D WENDY_SDK sdk/swift/Host/Sources/WendyHost/*.swift
framework "$out" "$sdk" WendyHost "$out/libwendydesktop.a"
compile WendyPlayback sdk/swift/Playback/Sources/WendyPlayback/*.swift
framework "$out" "$sdk" WendyPlayback
compile WendyKit -D WENDY_SDK sdk/swift/Sources/WendyKit/*.swift
framework "$out" "$sdk" WendyKit
[[ "$sdk" != macosx ]] || exit 0
ui=()
sites=()
for file in sdk/swift/Companion/Sources/{Shared,Shared/SiteTwin,iOS}/*.swift; do
    case "$file" in
        */SiteTwin/*|*/SiteReferenceCapture.swift|*/MobileSiteRobotPanel.swift|*/PhoneLensCalibrationView.swift) sites+=("$file") ;;
        *) ui+=("$file") ;;
    esac
done
compile WendyUI -D WENDY_COMPANION_SDK "${ui[@]}"
framework "$out" "$sdk" WendyUI
compile WendySites -D WENDY_COMPANION_SDK "${sites[@]}"
framework "$out" "$sdk" WendySites "$out/SiteLocalization.o" \
    "$cv"/lib/libopencv_{calib3d,features2d,flann,imgproc,core}.a
