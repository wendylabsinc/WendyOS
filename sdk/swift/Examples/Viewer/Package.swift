// swift-tools-version: 6.0
import PackageDescription
let package = Package(name: "OrchardViewer", platforms: [.macOS(.v15)],
    dependencies: [.package(name: "WendyCamera", path: "../WendyCamera")],
    targets: [.executableTarget(name: "Viewer", dependencies: [.product(name: "WendyCamera", package: "WendyCamera")])])
