import Testing

@testable import SwiftE2ETestingCLI

@Suite
struct LiteCameraCleanupTests {
    private static let label = "ci-lite-0123456789ab:camera"
    private static let originalNode = LoopbackCameraCleanup.Node(
        isCharacterDevice: true,
        inode: 41,
        rawDevice: 96
    )

    @Test
    func `removes only the Lite camera node with its exact label and ABI`() throws {
        let fake = FakeOperations()
        try LoopbackCameraCleanup.cleanup(
            label: Self.label,
            policy: LoopbackCameraCleanup.lite,
            operations: fake.operations()
        )

        #expect(fake.openedPaths == ["/dev/v4l2loopback"])
        #expect(fake.removals.count == 1)
        #expect(fake.removals.first?.number == 96)
        #expect(fake.closedDescriptors == [7])
        #expect(
            fake.inspectedPaths == ["/dev/video96", "/dev/video96"]
        )
        #expect(
            fake.readPaths == [
                "/sys/module/v4l2loopback/version",
                "/sys/class/video4linux/video96/name",
                "/sys/class/video4linux/video96/name",
            ]
        )
    }

    @Test
    func `absent node is a no-op and malformed label cannot inspect a node`() throws {
        let absent = FakeOperations(node: nil)
        try LoopbackCameraCleanup.cleanup(
            label: Self.label,
            policy: LoopbackCameraCleanup.lite,
            operations: absent.operations()
        )
        #expect(absent.openedPaths.isEmpty)
        #expect(absent.removals.isEmpty)

        let malformed = FakeOperations()
        #expect(
            throws: LoopbackCameraCleanup.Failure.invalidLabel(
                "expected this invocation's unique Lite camera label"
            )
        ) {
            try LoopbackCameraCleanup.cleanup(
                label: "ci-lite-0123456789ab",
                policy: LoopbackCameraCleanup.lite,
                operations: malformed.operations()
            )
        }
        let trailingNewline = FakeOperations()
        #expect(
            throws: LoopbackCameraCleanup.Failure.invalidLabel(
                "expected this invocation's unique Lite camera label"
            )
        ) {
            try LoopbackCameraCleanup.cleanup(
                label: Self.label + "\n",
                policy: LoopbackCameraCleanup.lite,
                operations: trailingNewline.operations()
            )
        }
        #expect(trailingNewline.inspectedPaths.isEmpty)
        #expect(malformed.inspectedPaths.isEmpty)
        #expect(malformed.openedPaths.isEmpty)
    }

    @Test
    func `rejects another owner ABI or changed node before ioctl`() {
        let regularFile = FakeOperations(
            node: .init(isCharacterDevice: false, inode: 41, rawDevice: 96)
        )
        #expect(throws: LoopbackCameraCleanup.Failure.unexpectedNode) {
            try LoopbackCameraCleanup.cleanup(
                label: Self.label,
                policy: LoopbackCameraCleanup.lite,
                operations: regularFile.operations()
            )
        }
        #expect(regularFile.openedPaths.isEmpty)

        let wrongLabel = FakeOperations(names: ["someone-else", "someone-else"])
        #expect(throws: LoopbackCameraCleanup.Failure.unexpectedLabel) {
            try LoopbackCameraCleanup.cleanup(
                label: Self.label,
                policy: LoopbackCameraCleanup.lite,
                operations: wrongLabel.operations()
            )
        }
        #expect(wrongLabel.openedPaths.isEmpty)

        let wrongVersion = FakeOperations(version: "0.15.3")
        #expect(throws: LoopbackCameraCleanup.Failure.unexpectedABI) {
            try LoopbackCameraCleanup.cleanup(
                label: Self.label,
                policy: LoopbackCameraCleanup.lite,
                operations: wrongVersion.operations()
            )
        }
        #expect(wrongVersion.openedPaths.isEmpty)

        let replacement = FakeOperations(nodes: [
            Self.originalNode,
            .init(isCharacterDevice: true, inode: 42, rawDevice: 96),
        ])
        #expect(throws: LoopbackCameraCleanup.Failure.changedNode) {
            try LoopbackCameraCleanup.cleanup(
                label: Self.label,
                policy: LoopbackCameraCleanup.lite,
                operations: replacement.operations()
            )
        }
        #expect(replacement.removals.isEmpty)
        #expect(replacement.closedDescriptors == [7])
    }

    @Test
    func `requires root on a GitHub hosted Linux runner`() {
        let environment = ["GITHUB_ACTIONS": "true", "RUNNER_ENVIRONMENT": "github-hosted"]
        #expect(
            LiteCameraCleanupCommand.isAuthorized(
                environment: environment,
                isLinux: true,
                effectiveUser: 0
            )
        )
        #expect(
            !LiteCameraCleanupCommand.isAuthorized(
                environment: [:],
                isLinux: true,
                effectiveUser: 0
            )
        )
        #expect(
            !LiteCameraCleanupCommand.isAuthorized(
                environment: environment,
                isLinux: false,
                effectiveUser: 0
            )
        )
        #expect(
            !LiteCameraCleanupCommand.isAuthorized(
                environment: environment,
                isLinux: true,
                effectiveUser: 501
            )
        )
    }

    private final class FakeOperations {
        private(set) var inspectedPaths: [String] = []
        private(set) var readPaths: [String] = []
        private(set) var openedPaths: [String] = []
        private(set) var removals: [(descriptor: Int32, number: UInt32)] = []
        private(set) var closedDescriptors: [Int32] = []
        private var nodes: [LoopbackCameraCleanup.Node?]
        private var names: [String]
        private let version: String
        private var nodePresent = true

        init(
            node: LoopbackCameraCleanup.Node? = LiteCameraCleanupTests.originalNode,
            nodes: [LoopbackCameraCleanup.Node?]? = nil,
            names: [String]? = nil,
            version: String = "0.15.4"
        ) {
            self.nodes = nodes ?? [node, node]
            self.names = names ?? [LiteCameraCleanupTests.label, LiteCameraCleanupTests.label]
            self.version = version
        }

        func operations() -> LoopbackCameraCleanup.Operations {
            LoopbackCameraCleanup.Operations(
                inspect: { [self] path in
                    inspectedPaths.append(path)
                    guard !nodes.isEmpty else { return nil }
                    return nodes.removeFirst()
                },
                readText: { [self] path in
                    readPaths.append(path)
                    if path == LoopbackCameraCleanup.lite.versionPath { return version }
                    guard !names.isEmpty else { return "" }
                    return names.removeFirst()
                },
                openControl: { [self] path in
                    openedPaths.append(path)
                    return 7
                },
                removeNode: { [self] descriptor, number in
                    removals.append((descriptor, number))
                    nodePresent = false
                },
                closeControl: { [self] descriptor in closedDescriptors.append(descriptor) },
                nodeExists: { [self] _ in nodePresent },
                uptime: { 0 },
                sleep: { _ in }
            )
        }
    }
}
