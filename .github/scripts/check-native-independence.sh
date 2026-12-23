#!/bin/bash
# deps inspects working-tree imports. Product modes build the committed HEAD
# without CLI sources, a bundled worker, or the developer's CLI on PATH.
set -euo pipefail
cd "$(dirname "$0")/../.."
root=$PWD
stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT
export GOWORK=off CGO_ENABLED=1
sdk=(./go/camera ./go/viewer ./go/deviceclient ./sdk/bridge)
forbidden='^(github.com/(wendylabsinc/wendy/go/(internal/cli|cmd)|spf13/cobra|charmbracelet/bubbletea)|charm.land/bubbletea)(/|$)'
check_graph() {
    local os=$1 arch=$2 group=$3
    shift 3
    echo "Checking $group on $os/$arch with cgo"
    # Do not use -e. Missing roots, failed imports and cycles must fail CI.
    GOOS=$os GOARCH=$arch go list -mod=readonly -deps "$@" > "$stage/deps" || return 1
    if grep -E "$forbidden" "$stage/deps"; then
        echo "Forbidden command or terminal dependency in $group" >&2
        return 1
    fi
}
check_libraries() {
    local os=$1 arch=$2
    # Include test imports and fixtures outside the product dependency graphs.
    # Ask Go for the roots so platform constraints and nested modules apply.
    GOOS=$os GOARCH=$arch go list -find -mod=readonly ./go/... |
        awk -F/ -v os="$os" '
            $5 == "cmd" { next }
            $5 != "internal" || $6 == "shared" { print; next }
            os == "linux" && $6 != "cli" && $6 != "native" { print }
        ' > "$stage/roots"
    test -s "$stage/roots"
    local libraries=()
    while IFS= read -r pkg; do libraries+=("$pkg"); done < "$stage/roots"
    check_graph "$os" "$arch" "libraries and tests" -test "${libraries[@]}"
    if grep -E '^github.com/wendylabsinc/wendy/(go/internal/native|apps|sdk)(/|$)' "$stage/deps"; then
        echo "Go libraries must be independent of product hosts and native SDKs" >&2
        exit 1
    fi
}
check_target() {
    local roots=(./go/internal/native/backend ./go/internal/native/mobile ./go/internal/native/host)
    case "$1" in
        android) roots+=(./go/internal/native/android) ;;
        *) roots+=(./go/internal/native/apple ./go/internal/native/applevpn) ;;
    esac
    check_graph "$1" "$2" SDK "${sdk[@]}" || return 1
    check_graph "$1" "$2" product "${roots[@]}"
}
case "${1:-}" in
    deps)
        for os in linux windows darwin ios android; do
            for arch in arm64 amd64; do
                check_libraries "$os" "$arch"
            done
        done
        check_graph linux amd64 "native tests" -test ./go/internal/native/... ./sdk/bridge
        failed=0
        check_graph linux amd64 shared "${sdk[@]}" ./go/internal/native/backend \
            ./go/internal/native/mobile || failed=1
        for os in darwin ios android; do
            for arch in arm64 amd64; do
                check_target "$os" "$arch" || failed=1
            done
        done
        exit "$failed"
        ;;
    macos|ios|android) ;;
    *) echo "Usage: $0 deps|macos|ios|android" >&2; exit 2 ;;
esac

git archive HEAD go.mod go.sum go apps sdk docs plugins/wendy-agentic-coding/skills \
    ':!go/internal/cli' ':!go/cmd/wendy' | tar -x -C "$stage"
toolchain=$(go env GOROOT)
export PATH="$toolchain/bin:/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
export WENDY_BUNDLE_CLI=NO
cd "$stage"
if [[ -e go/internal/cli || -e go/cmd/wendy ]] || command -v wendy; then
    echo "Remove the CLI from the isolated build environment" >&2
    exit 1
fi

if [[ $1 == android ]]; then
    case $(uname -s) in
        Linux) host=linux-x86_64 ;;
        Darwin) host=darwin-x86_64 ;;
        *) exit 2 ;;
    esac
    ndk="${ANDROID_NDK_HOME:?Set ANDROID_NDK_HOME}/toolchains/llvm/prebuilt/$host/bin"
    for arch in arm64 amd64; do
        check_target android "$arch"
        if [[ $arch == arm64 ]]; then target=aarch64; else target=x86_64; fi
        GOOS=android GOARCH="$arch" CC="$ndk/$target-linux-android28-clang" \
            go build -ldflags=-checklinkname=0 -buildmode=c-shared -o "$stage/camera-$arch.so" ./go/internal/native/android
    done
    export WENDY_ANDROID_ABIS=arm64-v8a,x86_64
    cd apps/android
    ./gradlew --no-daemon --max-workers=2 :app:assembleDebug
    unzip -Z1 app/build/outputs/apk/debug/app-debug.apk > "$stage/entries"
    for abi in arm64-v8a x86_64; do
        grep -Fx "lib/$abi/libwendy.so" "$stage/entries"
    done
else
    # Reuse only the checked OpenCV build, never an existing Go archive or app.
    mkdir -p apps/apple/Build
    if [[ -d "$root/apps/apple/Build/VisualRecognition" ]]; then
        ln -s "$root/apps/apple/Build/VisualRecognition" apps/apple/Build/
    fi
    if [[ $1 == macos ]]; then
        check_target darwin "$(go env GOARCH)"
        go build -buildmode=c-archive -o "$stage/camera.a" ./go/internal/native/apple
        scheme=WendyDesktop
        destination='platform=macOS'
        product=Debug/WendyDesktop.app
    else
        check_target ios arm64
        sysroot=$(xcrun --sdk iphoneos --show-sdk-path)
        GOOS=ios GOARCH=arm64 SDKROOT="$sysroot" CC="$(xcrun --sdk iphoneos --find clang) -target arm64-apple-ios18.0" \
            CGO_CFLAGS="-isysroot $sysroot -O2" CGO_LDFLAGS="-isysroot $sysroot -lresolv" \
            go build -buildmode=c-archive -o "$stage/camera.a" ./go/internal/native/apple
        scheme=WendyMobile
        destination='generic/platform=iOS'
        product=Debug-iphoneos/WendyMobile.app
    fi
    cd apps/apple
    xcodegen generate
    xcodebuild -project WendyDesktop.xcodeproj -scheme "$scheme" -destination "$destination" \
        -configuration Debug -derivedDataPath Build/DerivedData -jobs "${GOMAXPROCS:-4}" \
        CODE_SIGNING_ALLOWED=NO WENDY_BUNDLE_CLI=NO build
    test ! -e Build/wendy
    find "Build/DerivedData/Build/Products/$product" -name wendy > "$stage/entries"
fi
if grep -E '(^|/)wendy$' "$stage/entries"; then
    echo "Unexpected CLI binary in product" >&2
    exit 1
fi
echo "Built $1 product and SDK bridge without CLI"
