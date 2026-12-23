#!/bin/bash
set -euo pipefail
cd "$(dirname "$0")"
case "$(uname -s)" in
    Darwin) host=darwin-x86_64 ;;
    Linux) host=linux-x86_64 ;;
    *) echo "Use macOS or Linux to build the native SDK" >&2; exit 2 ;;
esac
bin="${ANDROID_NDK_HOME:?Set ANDROID_NDK_HOME to Android NDK r29 or later}/toolchains/llvm/prebuilt/$host/bin"
variant=$1
tags=
case "$variant" in
    debug) tags=viewerfixture ;;
    release) ;;
    *) exit 2 ;;
esac
# Isolate the test server, even when building both variants in one invocation.
for abi in arm64-v8a x86_64; do
    case "$abi" in
        arm64-v8a) arch=arm64; target=aarch64-linux-android ;;
        x86_64) arch=amd64; target=x86_64-linux-android ;;
    esac
    out="build/generated/native/$variant/$abi"
    mkdir -p "$out"
    CC="$bin/${target}28-clang" CGO_ENABLED=1 GOOS=android GOARCH="$arch" GOFLAGS= \
        go build -trimpath -ldflags="-s -w -checklinkname=0 -extldflags=-Wl,-z,max-page-size=16384" \
        -tags "$tags" -buildmode=c-shared -o "$out/libwendy.so" ../../go/internal/native/android
    rm -f "$out/libwendy.h"
done
