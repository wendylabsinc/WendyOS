// swift-tools-version: 6.0
import PackageDescription

// Hosts link their own libwendydesktop archive. Pulling in the standalone
// camera XCFramework here would embed a second Go runtime in the process.
let package = Package(
    name: "WendyHost",
    platforms: [.macOS(.v15), .iOS(.v18)],
    products: [.library(name: "WendyHost", targets: ["WendyHost"])],
    targets: [
        .systemLibrary(name: "CWendyHost"),
        .target(name: "WendyHost", dependencies: ["CWendyHost"])
    ]
)
