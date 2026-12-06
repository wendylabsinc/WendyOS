// swift-tools-version: 6.1
import PackageDescription

let swiftSettings: [SwiftSetting] = [
    .enableUpcomingFeature("ExistentialAny"),
    .enableUpcomingFeature("MemberImportVisibility"),
    .enableUpcomingFeature("InternalImportsByDefault"),
]

let package = Package(
    name: "WendyE2ETesting",
    platforms: [
        .macOS(.v15)
    ],
    products: [
        .library(name: "WendyE2ETesting", targets: ["WendyE2ETesting"]),
        .executable(name: "wendy-e2e-process", targets: ["WendyE2EProcess"]),
        .executable(name: "swift-e2e-testing", targets: ["SwiftE2ETestingCLI"]),
    ],
    dependencies: [
        .package(url: "https://github.com/swiftlang/swift-subprocess.git", from: "0.4.0"),
        .package(url: "https://github.com/apple/swift-argument-parser.git", from: "1.6.0"),
        .package(url: "https://github.com/apple/swift-system", from: "1.6.0"),
        .package(url: "https://github.com/ajevans99/swift-json-schema.git", exact: "0.15.0"),
        .package(url: "https://github.com/apple/swift-crypto.git", from: "4.0.0"),
        .package(
            url: "https://github.com/apple/swift-certificates.git",
            revision: "1c664223f60de3dd625fa2e31092d40167d3b65b",
            traits: ["MLDSA"]
        ),
        .package(url: "https://github.com/apple/swift-asn1.git", from: "1.1.0"),
    ],
    targets: [
        .target(
            name: "CLocalChatPlatform",
            path: "Sources/CLocalChatPlatform",
            publicHeadersPath: "."
        ),
        .target(
            name: "WendyE2ETesting",
            dependencies: [
                .target(name: "CWendyProcess", condition: .when(platforms: [.linux, .macOS])),
                .product(name: "Subprocess", package: "swift-subprocess"),
                .product(name: "SystemPackage", package: "swift-system"),
            ],
            path: "Sources/WendyE2ETesting",
            swiftSettings: swiftSettings
        ),
        .target(name: "CWendyProcess"),
        .systemLibrary(name: "CLinuxProcess"),
        .target(
            name: "WendyE2EWorkspace",
            dependencies: [
                .product(name: "Crypto", package: "swift-crypto", condition: .when(platforms: [.linux, .macOS])),
            ],
            swiftSettings: swiftSettings,
            linkerSettings: [.linkedLibrary("Ws2_32", .when(platforms: [.windows]))]
        ),
        .executableTarget(
            name: "WendyE2EProcess",
            dependencies: [
                "WendyE2ETesting",
                .target(name: "CLocalChatPlatform", condition: .when(platforms: [.linux, .macOS])),
                .target(name: "CWendyProcess", condition: .when(platforms: [.linux, .macOS])),
            ],
            swiftSettings: swiftSettings
        ),
        .executableTarget(
            name: "SwiftE2ETestingCLI",
            dependencies: [
                "WendyE2EWorkspace",
                .target(name: "CameraDevice", condition: .when(platforms: [.linux])),
                "WendyE2ETesting",
                .product(name: "ArgumentParser", package: "swift-argument-parser"),
                .product(name: "Subprocess", package: "swift-subprocess"),
                .product(name: "SystemPackage", package: "swift-system"),
                .product(name: "Crypto", package: "swift-crypto", condition: .when(platforms: [.linux, .macOS])),
            ],
            path: "Sources/SwiftE2ETestingCLI",
            swiftSettings: swiftSettings
        ),
        .testTarget(
            name: "WendyE2ETestingTests",
            dependencies: ["WendyE2ETesting"],
            path: "Tests/WendyE2ETestingTests",
            resources: [.copy("Fixtures")],
            swiftSettings: swiftSettings
        ),
        .testTarget(
            name: "SwiftE2ETestingCLITests",
            dependencies: [
                "SwiftE2ETestingCLI",
                "WendyE2ETests",
                "WendyE2EWorkspace",
                .product(name: "JSONSchema", package: "swift-json-schema"),
            ],
            path: "Tests/SwiftE2ETestingCLITests",
            swiftSettings: swiftSettings
        ),
        .target(name: "CameraDevice", path: "Tests/CameraDevice"),
        .testTarget(
            name: "WendyE2ETests",
            dependencies: [
                .target(name: "CLinuxProcess", condition: .when(platforms: [.linux])),
                .target(name: "CSQLite", condition: .when(platforms: [.linux])),
                "WendyE2EWorkspace",
                "WendyE2ETesting",
                .target(name: "CameraDevice", condition: .when(platforms: [.linux])),
                .target(name: "CLocalChatPlatform", condition: .when(platforms: [.linux, .macOS])),
                .product(name: "Crypto", package: "swift-crypto", condition: .when(platforms: [.linux, .macOS])),
                .product(name: "X509", package: "swift-certificates", condition: .when(platforms: [.linux, .macOS])),
                .product(name: "SwiftASN1", package: "swift-asn1", condition: .when(platforms: [.linux, .macOS])),
            ],
            path: "Tests/WendyE2ETests",
            swiftSettings: swiftSettings
        ),
        .systemLibrary(
            name: "CSQLite",
            pkgConfig: "sqlite3",
            providers: [.apt(["libsqlite3-dev"])]
        ),
    ]
)
