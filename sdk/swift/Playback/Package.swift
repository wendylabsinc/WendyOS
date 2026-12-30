// swift-tools-version: 6.0
import PackageDescription

let package = Package(
    name: "WendyPlayback",
    platforms: [.macOS(.v15), .iOS(.v18)],
    products: [.library(name: "WendyPlayback", targets: ["WendyPlayback"])],
    targets: [.target(name: "WendyPlayback")]
)
