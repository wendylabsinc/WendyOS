#!/bin/bash
set -eu
# Stage only the public Swift package when a destination is requested. A
# test archive must never silently replace a previously built live package.
if [[ -n "${SDK_OUTPUT:-}" ]]; then
    mkdir -p "$SDK_OUTPUT"
    SDK_OUTPUT="$(cd "$SDK_OUTPUT" && pwd)"
    if [[ -n "$(ls -A "$SDK_OUTPUT")" ]]; then
        echo "SDK_OUTPUT must be empty" >&2
        exit 1
    fi
elif [[ -n "${VIEWER_TAGS:-}" ]]; then
    echo "Set SDK_OUTPUT to a fresh directory for tagged builds" >&2
    exit 1
fi
cd "$(dirname "$0")"
out=$(mktemp -d)
trap 'rm -rf "$out"' EXIT
mkdir "$out/headers"
cp ../bridge/WendyNative.h "$out/headers/"
echo 'module WendyNative { header "WendyNative.h" export * }' > "$out/headers/module.modulemap"
args=()
for platform in ${PLATFORMS:-macosx iphoneos iphonesimulator}; do
    mkdir "$out/$platform"
    lib="$out/$platform/libWendyNative.a"
    (
        export SDKROOT="$(xcrun --sdk "$platform" --show-sdk-path)"
        export CGO_ENABLED=1 GOARCH=arm64
        case "$platform" in
        macosx) export GOOS=darwin MACOSX_DEPLOYMENT_TARGET=15.0; target=arm64-apple-macos15.0 ;;
        iphoneos) export GOOS=ios; target=arm64-apple-ios18.0 ;;
        iphonesimulator) export GOOS=ios; target=arm64-apple-ios18.0-simulator ;;
        *) exit 2 ;;
        esac
        clang=$(xcrun --sdk "$platform" --find clang)
        export CC="$clang -target $target"
        export CGO_CFLAGS="-O2 -isysroot $SDKROOT" CGO_LDFLAGS="-isysroot $SDKROOT -lresolv"
        export CGO_CXXFLAGS="$CGO_CFLAGS"
        build_slice() {
            go build -trimpath -tags "wendy_sdk ${VIEWER_TAGS:-}" -buildmode=c-archive -o "$1" ../../go/internal/native/apple
        }
        # Generic simulator and macOS builds link both architectures.
        if [[ $platform == iphoneos ]]; then
            build_slice "$lib"
        else
            build_slice "$out/$platform/arm64.a"
            export GOARCH=amd64 CC="$clang -target ${target/arm64/x86_64}"
            build_slice "$out/$platform/x86_64.a"
            xcrun lipo -create "$out/$platform/arm64.a" "$out/$platform/x86_64.a" -output "$lib"
        fi
    )
    args+=(-library "$lib" -headers "$out/headers")
done
xcodebuild -create-xcframework "${args[@]}" -output "$out/WendyNative.xcframework"
if [[ -n "${SDK_OUTPUT:-}" ]]; then
    cp -R Package.swift README.md Sources "$SDK_OUTPUT/"
    mkdir "$SDK_OUTPUT/Playback"
    cp -R Playback/Sources "$SDK_OUTPUT/Playback/"
    cd "$SDK_OUTPUT"
fi
# SwiftPM accepts a zip as a local binary target. The uncompressed simulator
# and macOS archives can each exceed GitHub's individual file size limit.
ditto -c -k --keepParent --norsrc "$out/WendyNative.xcframework" "$out/WendyNative.xcframework.zip"
mv "$out/WendyNative.xcframework.zip" .
if [[ " ${PLATFORMS:-macosx} " == *" macosx "* ]]; then
    swift build -j "${GOMAXPROCS:-3}" --scratch-path "$out/swift-build"
fi
