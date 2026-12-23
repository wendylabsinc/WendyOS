// swift-tools-version: 6.0
import PackageDescription
let package = Package(name: "WendyCamera", platforms: [.macOS(.v15), .iOS(.v18)],
  products: [.library(name: "WendyCamera", targets: ["WendyCamera"])],
  targets: [
    .binaryTarget(name: "WendyNative", path: "WendyNative.xcframework.zip"),
    .target(name: "WendyPlayback", path: "Playback/Sources/WendyPlayback"),
    .target(name: "WendyCamera", dependencies: ["WendyNative", "WendyPlayback"], linkerSettings: [
       .linkedFramework("DiskArbitration", .when(platforms: [.macOS])),
       .linkedFramework("CoreAudio", .when(platforms: [.macOS])),
       .linkedFramework("AVFoundation"), .linkedFramework("AudioToolbox"),
       .linkedFramework("Security"), .linkedFramework("SystemConfiguration"),
       .linkedFramework("CoreFoundation"), .linkedFramework("IOKit", .when(platforms: [.macOS])),
       .linkedFramework("CoreBluetooth"), .linkedFramework("Foundation"), .linkedLibrary("resolv")
    ])
  ], swiftLanguageModes: [.v6])
