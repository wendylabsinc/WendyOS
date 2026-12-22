// swift-tools-version: 6.0
import PackageDescription
let package = Package(name: "OrchardContract", platforms: [.macOS(.v15), .iOS(.v18)],
    dependencies: [.package(name: "WendyCamera", path: "../WendyCamera")],
    targets: [.testTarget(name: "Contract", dependencies: [.product(name: "WendyCamera", package: "WendyCamera")],
                          path: "Tests", resources: [.copy("test.h264")])])
