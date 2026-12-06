import Foundation

#if os(Linux)
    import Glibc
#endif

struct Go2ReplayCameraCleanup {
    struct Node: Equatable {
        let isCharacterDevice: Bool
        let inode: UInt64
        let rawDevice: UInt64
    }

    struct Operations {
        let inspect: (String) throws -> Node?
        let readText: (String) throws -> String
        let openControl: (String) throws -> Int32
        let removeNode: (Int32, UInt32) throws -> Void
        let closeControl: (Int32) -> Void
        let nodeExists: (String) -> Bool
        let uptime: () -> TimeInterval
        let sleep: (TimeInterval) -> Void
    }

    enum Failure: Error, LocalizedError, Equatable {
        case invalidLabel
        case unexpectedNode
        case unexpectedABI
        case unexpectedLabel
        case changedNode
        case nodeRemained
        case unsupportedPlatform

        var errorDescription: String? {
            switch self {
            case .invalidLabel:
                "expected this invocation's unique Go2 camera label"
            case .unexpectedNode:
                "refusing a non-character or symlink camera node"
            case .unexpectedABI:
                "unexpected loopback control ABI"
            case .unexpectedLabel:
                "refusing to remove another camera label"
            case .changedNode:
                "reserved camera changed before cleanup"
            case .nodeRemained:
                "owned camera node remained after removal"
            case .unsupportedPlatform:
                "Go2 camera cleanup is supported only on Linux"
            }
        }
    }

    static let nodePath = "/dev/video128"
    static let controlPath = "/dev/v4l2loopback"
    static let versionPath = "/sys/module/v4l2loopback/version"
    static let namePath = "/sys/class/video4linux/video128/name"
    static let nodeNumber: UInt32 = 128
    static let timeout: TimeInterval = 2
    static let pollInterval: TimeInterval = 0.02

    static func cleanup(label: String, operations: Operations) throws {
        guard
            label.range(
                of: "^ci-go2-[0-9a-f]{12}$",
                options: .regularExpression
            ) != nil
        else {
            throw Failure.invalidLabel
        }

        guard let before = try operations.inspect(nodePath) else { return }
        guard before.isCharacterDevice else { throw Failure.unexpectedNode }
        guard
            try operations.readText(versionPath).trimmingCharacters(in: .whitespacesAndNewlines)
                == "0.15.4"
        else {
            throw Failure.unexpectedABI
        }
        guard
            try operations.readText(namePath).trimmingCharacters(in: .whitespacesAndNewlines)
                == label
        else {
            throw Failure.unexpectedLabel
        }

        let descriptor = try operations.openControl(controlPath)
        defer { operations.closeControl(descriptor) }

        guard let current = try operations.inspect(nodePath), current == before,
            try operations.readText(namePath).trimmingCharacters(in: .whitespacesAndNewlines)
                == label
        else {
            throw Failure.changedNode
        }

        try operations.removeNode(descriptor, nodeNumber)
        let deadline = operations.uptime() + timeout
        while operations.nodeExists(nodePath) {
            guard operations.uptime() < deadline else { throw Failure.nodeRemained }
            operations.sleep(pollInterval)
        }
    }

    static func systemOperations() throws -> Operations {
        #if os(Linux)
            return Operations(
                inspect: { path in
                    var metadata = stat()
                    guard Glibc.lstat(path, &metadata) == 0 else {
                        if errno == ENOENT { return nil }
                        throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
                    }
                    return Node(
                        isCharacterDevice: (metadata.st_mode & mode_t(S_IFMT)) == mode_t(S_IFCHR),
                        inode: UInt64(metadata.st_ino),
                        rawDevice: UInt64(metadata.st_rdev)
                    )
                },
                readText: { path in
                    try String(contentsOfFile: path, encoding: .utf8)
                },
                openControl: { path in
                    let descriptor = Glibc.open(path, O_RDWR | O_CLOEXEC)
                    guard descriptor >= 0 else {
                        throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
                    }
                    return descriptor
                },
                removeNode: { descriptor, number in
                    guard Glibc.ioctl(descriptor, UInt(0x4004_7E02), CInt(number)) == 0 else {
                        throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
                    }
                },
                closeControl: { _ = Glibc.close($0) },
                nodeExists: { FileManager.default.fileExists(atPath: $0) },
                uptime: { ProcessInfo.processInfo.systemUptime },
                sleep: { Thread.sleep(forTimeInterval: $0) }
            )
        #else
            throw Failure.unsupportedPlatform
        #endif
    }
}
