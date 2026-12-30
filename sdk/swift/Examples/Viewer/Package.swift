// swift-tools-version: 6.0
import PackageDescription
let package = Package(name: "OrchardViewer", platforms: [.macOS(.v15)],
    dependencies: [.package(name: "WendyKit", path: "../WendyKit")],
    targets: [.executableTarget(name: "Viewer", dependencies: [.product(name: "WendyKit", package: "WendyKit")])])
