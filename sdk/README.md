# Wendy SDKs

Build a viewer under your own module path, bundle ID or application ID. These
previews use a local Go module proxy, a tagged Swift package and a Maven
repository. No public SDK registry is required. If you have a staged package, start with
[SwiftUI](swift/README.md) or [Jetpack Compose](kotlin/README.md).
The commands below are for maintainers staging a build from source.
Use artifacts from the same commit. Each platform shares a single runtime across its SDK modules.

| Consumer | Dependency | Compatibility |
| --- | --- | --- |
| [Go](../go/examples/viewer) | `github.com/wendylabsinc/wendy/go/viewer` | Go 1.27.5 or later |
| [Swift](swift) | `WendyKit` at `0.1.0-local` | Swift 6, iOS 18+ or macOS 15+ |
| [Kotlin](kotlin) | `dev.wendy:wendy-kit:0.1.0-local` | Android API 28+, arm64-v8a and x86_64, Kotlin 2.3.20, JDK 17 |

The staging commands below start at the root of a clean checkout and require
Go. Once staged, the Swift and Android apps need only the corresponding
package and their platform tools. Use a new version for each shared build.

## Go

Stage the committed module and install the example from an independent
project. The version is pinned in the project's `go.mod`. Keep the checksum
exception scoped to the locally generated module.

```sh
stage=$(mktemp -d)
version=$(go run ./sdk/tools/stagego "$stage/proxy")
(
  export PATH="$(go env GOROOT)/bin:$PATH"
  export GOPROXY="file://$stage/proxy,$(go env GOPROXY)"
  export GONOSUMDB=github.com/wendylabsinc/wendy
  cd "$stage"
  go mod init example.org/trailcam
  go get "github.com/wendylabsinc/wendy/go/examples/viewer@$version"
  GOBIN="$stage" go install github.com/wendylabsinc/wendy/go/examples/viewer
)
```

Supply a private JSON file with `tenant`, `asset`, the exported login object
in `login`, and the camera ID in `id`. The example prints the camera list to
stderr and writes H.264 to stdout.

```sh
"$stage/viewer" < viewer.json | ffplay -f h264 -i -
```

## Swift

Build the Apple package on a Mac with Xcode, CMake and Ninja.

```sh
package=$(mktemp -d)/WendyKit
bash sdk/swift/build.sh "$package"
```

Add that folder as a local package in Xcode. Link `WendyKit` for accounts, device services and camera
streaming or choose the other products in the [Swift guide](swift).

## Kotlin

With Android SDK 36 and `ANDROID_NDK_HOME` pointing to NDK r29, stage the
release and build [Orchard](kotlin/examples/Orchard) from Maven.

```sh
bash sdk/kotlin/host/stage.sh
sdk/kotlin/gradlew -p sdk/kotlin/examples/Orchard \
  -PwendyRepository="$PWD/apps/android/build/wendy/repository" assembleDebug
```

For your own Compose app, add the staged repository to
`dependencyResolutionManagement.repositories` in `settings.gradle.kts` alongside
`google()` and `mavenCentral()`. Put the dependency in the app module.

```kotlin
// settings.gradle.kts
maven {
    url = uri("/absolute/path/to/build/repository")
    content { includeGroup("dev.wendy") }
}

// build.gradle.kts
implementation("dev.wendy:wendy-kit:0.1.0-local")
```

See the [Kotlin guide](kotlin) for account storage and lifecycle-aware playback.
