#!/bin/bash
# Rebuild without product entry points or CLI packages. Native hosts also
# embed mesh and enrollment services used by the agent.
set -euo pipefail
cd "$(dirname "$0")/../.."
repo=$PWD
stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT
mkdir "$stage/source"
# Keep the public Go viewer independent of the embedded services too.
exclude=(':!go/internal/cli' ':!go/cmd' ':!go/macos' ':!go/android' ':!go/apps')
if [[ ${1:-} == go ]]; then exclude+=(':!go/internal/agent'); fi
git archive HEAD go.mod go.sum go sdk docs plugins/wendy-agentic-coding/skills \
    "${exclude[@]}" |
    tar -x -C "$stage/source"
cd "$stage/source"
export GOWORK=off
case "${1:-}" in
    go)
        go test -race -tags viewerfixture ./go/viewer ./go/camera ./sdk/bridge
        # Make Go enforce its internal package boundary from an unrelated module.
        toolchain=$(go env GOROOT)
        export PATH="$toolchain/bin:$PATH"
        module=github.com/wendylabsinc/wendy
        version=$(cd "$repo" && go run ./sdk/tools/stagego "$stage/proxy")
        export GOPROXY="file://$stage/proxy,$(go env GOPROXY)" GONOSUMDB="$module"
        mkdir "$stage/orchard"
        cp go/examples/viewer/main.go "$stage/orchard/"
        cd "$stage/orchard"
        go mod init example.org/orchard
        go get "$module/go/examples/viewer@$version"
        go build -mod=readonly -o orchard .
        GOBIN="$PWD" go install "$module/go/examples/viewer"
        go mod verify
        if ./viewer >video 2>error <<<'{"tenant":"example","asset":"example"}'; then
            echo 'Viewer accepted missing credentials' >&2
            exit 1
        fi
        grep -x signIn error
        test ! -s video
        ;;
    swift)
        SIMULATOR_UDID="${SIMULATOR_UDID:-auto}" bash sdk/swift/test.sh
        SDK_OUTPUT="$stage/ContractDocs" bash sdk/swift/build-contract.sh
        # Check the documentation shipped with the package, including symbol links.
        (cd "$stage/ContractDocs" && xcodebuild docbuild -scheme WendyCamera \
            -destination 'platform=macOS' -derivedDataPath "$stage/Docs" \
            -jobs "${GOMAXPROCS:-3}" OTHER_DOCC_FLAGS=--warnings-as-errors)
        bash "$repo/sdk/swift/build.sh" "$stage/WendyCamera"
        cp -R sdk/swift/Examples/Viewer "$stage/"
        python3 - "$stage" <<'PYTHON'
from pathlib import Path
import sys

stage = Path(sys.argv[1])

# Compile the quick start and DocC code blocks from the importing application.
catalog = stage / 'ContractDocs/Sources/WendyCamera/WendyCamera.docc/WendyCamera.md'
snippets = [part.split('```', 1)[0] for part in catalog.read_text().split('```swift\n')[1:]]
guide = (stage / 'ContractDocs/README.md').read_text()
snippets.append(guide.split('```swift\n', 1)[1].split('```', 1)[0])
(stage / 'Viewer/Sources/Viewer/GuideExamples.swift').write_text('\n'.join(snippets))
PYTHON
        cd "$stage/Viewer"
        swift build -j "${GOMAXPROCS:-3}"
        cp Deployment.example.json Sources/Viewer/Deployment.json
        bash generate.sh
        for target in Orchard OrchardMac; do
            domain=$(/usr/libexec/PlistBuddy -c 'Print :com.apple.developer.associated-domains:0' "$target.entitlements")
            test "$domain" = webcredentials:viewer.example.invalid
        done
        for platform in 'iOS Simulator' iOS; do
            xcodebuild -jobs "${GOMAXPROCS:-3}" -project Orchard.xcodeproj -scheme Orchard \
                -destination "generic/platform=$platform" \
                -derivedDataPath "$stage/Build" CODE_SIGNING_ALLOWED=NO ARCHS=arm64 build
        done
        for sdk in iphoneos iphonesimulator; do
            cmp Deployment.example.json "$stage/Build/Build/Products/Debug-$sdk/Orchard.app/Deployment.json"
        done
        ;;
    kotlin)
        bash "$repo/sdk/kotlin/host/stage.sh"
        sdk/kotlin/gradlew --max-workers=2 -p sdk/kotlin :assembleDebugAndroidTest
        cp -R sdk/kotlin/examples/Orchard "$stage/MavenViewer"
        # Compile the guide in an unrelated app and exercise R8 with the release AAR.
        python3 - "$stage/MavenViewer" <<'PYTHON'
from pathlib import Path
import sys

example = Path('sdk/kotlin/README.md').read_text().split('```kotlin\nimport ', 1)[1].split('```', 1)[0]
source = Path(sys.argv[1]) / 'src/main/java/example/orchard/GuideExample.kt'
source.write_text("package example.orchard\n\nimport " + example)
PYTHON
        sdk/kotlin/gradlew --max-workers=2 -p "$stage/MavenViewer" \
            -PwendyRepository="$repo/apps/android/build/wendy/repository" assembleDebug assembleRelease
        bash sdk/kotlin/check.sh "$stage/Android"
        bash sdk/kotlin/test-emulator.sh "$stage/Android/debug"/build/outputs/apk/debug/*.apk \
            "${VIEWER_AVD:?Set VIEWER_AVD to a dedicated Android test AVD}" \
            sdk/kotlin/build/outputs/apk/androidTest/debug/WendyCamera-debug-androidTest.apk
        ;;
    *)
        echo "Usage: $0 go|swift|kotlin" >&2
        exit 2
        ;;
esac
