import Foundation
import Testing

@testable import SwiftE2ETestingCLI

@Suite
struct Go2CameraCleanupTests {
    private static let label = "ci-go2-0123456789ab"
    private static let originalNode = Go2ReplayCameraCleanup.Node(
        isCharacterDevice: true,
        inode: 41,
        rawDevice: 128
    )

    @Test
    func `removes only the matching character device after exact ABI and label checks`() throws {
        let fake = FakeOperations()
        try Go2ReplayCameraCleanup.cleanup(label: Self.label, operations: fake.operations())

        #expect(fake.openedPaths == [Go2ReplayCameraCleanup.controlPath])
        #expect(fake.removals.count == 1)
        let removal = try #require(fake.removals.first)
        #expect(removal.descriptor == 7)
        #expect(removal.number == 128)
        #expect(fake.closedDescriptors == [7])
        #expect(
            fake.inspectedPaths == [
                Go2ReplayCameraCleanup.nodePath,
                Go2ReplayCameraCleanup.nodePath,
            ]
        )
        #expect(
            fake.readPaths == [
                Go2ReplayCameraCleanup.versionPath,
                Go2ReplayCameraCleanup.namePath,
                Go2ReplayCameraCleanup.namePath,
            ]
        )
        #expect(fake.existsChecks == 1)
    }

    @Test
    func `accepts an already absent node without opening the control device`() throws {
        let fake = FakeOperations(node: nil)
        try Go2ReplayCameraCleanup.cleanup(label: Self.label, operations: fake.operations())

        #expect(fake.openedPaths.isEmpty)
        #expect(fake.removals.isEmpty)
        #expect(fake.closedDescriptors.isEmpty)
    }

    @Test
    func `rejects invalid labels and unexpected node or ABI before ioctl`() throws {
        let invalidLabel = FakeOperations()
        #expect(
            throws: Go2ReplayCameraCleanup.Failure.invalidLabel(
                "expected this invocation's unique Go2 camera label"
            )
        ) {
            try Go2ReplayCameraCleanup.cleanup(
                label: "other",
                operations: invalidLabel.operations()
            )
        }
        #expect(invalidLabel.inspectedPaths.isEmpty)

        let nonCharacter = FakeOperations(
            node: .init(isCharacterDevice: false, inode: 41, rawDevice: 128)
        )
        #expect(throws: Go2ReplayCameraCleanup.Failure.unexpectedNode) {
            try Go2ReplayCameraCleanup.cleanup(
                label: Self.label,
                operations: nonCharacter.operations()
            )
        }
        #expect(nonCharacter.openedPaths.isEmpty)

        let wrongVersion = FakeOperations(text: [Go2ReplayCameraCleanup.versionPath: "0.15.3\n"])
        #expect(throws: Go2ReplayCameraCleanup.Failure.unexpectedABI) {
            try Go2ReplayCameraCleanup.cleanup(
                label: Self.label,
                operations: wrongVersion.operations()
            )
        }
        #expect(wrongVersion.openedPaths.isEmpty)

        let wrongLabel = FakeOperations(text: [Go2ReplayCameraCleanup.namePath: "another\n"])
        #expect(throws: Go2ReplayCameraCleanup.Failure.unexpectedLabel) {
            try Go2ReplayCameraCleanup.cleanup(
                label: Self.label,
                operations: wrongLabel.operations()
            )
        }
        #expect(wrongLabel.openedPaths.isEmpty)
    }

    @Test
    func `rechecks node identity and label after opening the control device`() throws {
        let replacedNode = FakeOperations(nodes: [
            Self.originalNode,
            .init(isCharacterDevice: true, inode: 42, rawDevice: 128),
        ])
        #expect(throws: Go2ReplayCameraCleanup.Failure.changedNode) {
            try Go2ReplayCameraCleanup.cleanup(
                label: Self.label,
                operations: replacedNode.operations()
            )
        }
        #expect(replacedNode.removals.isEmpty)
        #expect(replacedNode.closedDescriptors == [7])

        let changedLabel = FakeOperations(names: [Self.label, "changed"])
        #expect(throws: Go2ReplayCameraCleanup.Failure.changedNode) {
            try Go2ReplayCameraCleanup.cleanup(
                label: Self.label,
                operations: changedLabel.operations()
            )
        }
        #expect(changedLabel.removals.isEmpty)
        #expect(changedLabel.closedDescriptors == [7])
    }

    @Test
    func `fails after the bounded removal wait and still closes the control`() throws {
        let fake = FakeOperations(removeMakesNodeDisappear: false)
        #expect(throws: Go2ReplayCameraCleanup.Failure.nodeRemained) {
            try Go2ReplayCameraCleanup.cleanup(label: Self.label, operations: fake.operations())
        }

        #expect(fake.closedDescriptors == [7])
        #expect(fake.now >= Go2ReplayCameraCleanup.timeout)
        #expect(fake.sleepIntervals.allSatisfy { $0 == Go2ReplayCameraCleanup.pollInterval })
    }

    private final class FakeOperations {
        private(set) var inspectedPaths: [String] = []
        private(set) var readPaths: [String] = []
        private(set) var openedPaths: [String] = []
        private(set) var removals: [(descriptor: Int32, number: UInt32)] = []
        private(set) var closedDescriptors: [Int32] = []
        private(set) var existsChecks = 0
        private(set) var sleepIntervals: [TimeInterval] = []
        private(set) var now: TimeInterval = 0

        private var nodes: [Go2ReplayCameraCleanup.Node?]
        private var names: [String]
        private let text: [String: String]
        private let removeMakesNodeDisappear: Bool
        private var nodePresent = true

        init(
            node: Go2ReplayCameraCleanup.Node? = Go2CameraCleanupTests.originalNode,
            nodes: [Go2ReplayCameraCleanup.Node?]? = nil,
            names: [String]? = nil,
            text: [String: String] = [:],
            removeMakesNodeDisappear: Bool = true
        ) {
            self.nodes = nodes ?? [node, node]
            self.names = names ?? [Go2CameraCleanupTests.label, Go2CameraCleanupTests.label]
            self.text = text
            self.removeMakesNodeDisappear = removeMakesNodeDisappear
        }

        func operations() -> Go2ReplayCameraCleanup.Operations {
            Go2ReplayCameraCleanup.Operations(
                inspect: { [self] path in
                    inspectedPaths.append(path)
                    guard !nodes.isEmpty else { return nil }
                    return nodes.removeFirst()
                },
                readText: { [self] path in
                    readPaths.append(path)
                    if let override = text[path] { return override }
                    if path == Go2ReplayCameraCleanup.versionPath {
                        return "0.15.4\n"
                    }
                    guard !names.isEmpty else { return "" }
                    return names.removeFirst()
                },
                openControl: { [self] path in
                    openedPaths.append(path)
                    return 7
                },
                removeNode: { [self] descriptor, number in
                    removals.append((descriptor, number))
                    nodePresent = !removeMakesNodeDisappear
                },
                closeControl: { [self] descriptor in closedDescriptors.append(descriptor) },
                nodeExists: { [self] _ in
                    existsChecks += 1
                    return nodePresent
                },
                uptime: { [self] in now },
                sleep: { [self] interval in
                    sleepIntervals.append(interval)
                    now += interval
                }
            )
        }
    }
}
