import ArgumentParser
import Foundation

#if os(Linux)
    import Glibc
#elseif os(macOS)
    import Darwin
#endif

struct Go2ReplayResultCommand: ParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "go2-replay-result",
        abstract: "Verify one recorded Go2 replay result.",
        shouldDisplay: false
    )

    @Option(name: .long, help: "Replay case name.")
    var name: String

    @Option(name: .long, help: "Expected process exit code.")
    var exitCode: Int32

    @Option(name: .long, help: "Replay log to validate.")
    var log: String

    @Option(name: .long, help: "SHA-256 of the admitted recording manifest.")
    var manifestSHA256: String

    @Option(name: .long, help: "Required diagnostic for an expected-failure control.")
    var expectedError: String?

    func run() throws {
        try Go2ReplayResult.verify(
            name: name,
            exitCode: exitCode,
            log: URL(fileURLWithPath: log),
            manifestSHA256: manifestSHA256,
            expectedError: expectedError
        )
        print("Go2 replay result verified: \(name)")
    }
}

enum Go2ReplayResult {
    enum Failure: Error, LocalizedError {
        case invalid(String)
        case systemCall(String, Int32)

        var errorDescription: String? {
            switch self {
            case .invalid(let message): message
            case .systemCall(let operation, let code): "\(operation) failed: errno \(code)"
            }
        }
    }

    static func verify(
        name: String,
        exitCode: Int32,
        log: URL,
        manifestSHA256: String,
        expectedError: String?
    ) throws {
        guard name.range(of: #"^[a-z0-9][a-z0-9-]{0,63}$"#, options: .regularExpression) != nil,
            manifestSHA256.range(of: #"^[a-f0-9]{64}$"#, options: .regularExpression) != nil
        else {
            throw Failure.invalid("invalid replay case name or manifest digest")
        }
        let text = try readLog(log)
        guard !text.contains("--- SKIP:") else {
            throw Failure.invalid("recorded replay skipped")
        }
        if let expectedError {
            guard !expectedError.isEmpty,
                exitCode == 1,
                text.contains(expectedError),
                text.contains("--- FAIL: TestGo2H264KernelServiceAndContainerDelivery ")
            else {
                throw Failure.invalid("expected Go2 replay failure was not observed: \(name)")
            }
            return
        }

        let testName = "TestGo2H264KernelServiceAndContainerDelivery"
        let capturePattern =
            #"GO2_RECORDED_CAPTURE_VERIFIED phase=[01] frames=[0-9]+ manifest=([a-f0-9]{64})"#
        let captures = try matches(capturePattern, in: text)
        let containerMarker = "GO2_RECORDED_KERNEL_CONTAINER_VERIFIED manifest=\(manifestSHA256);"
        guard exitCode == 0,
            text.contains("--- PASS: \(testName) "),
            captures == [manifestSHA256, manifestSHA256, manifestSHA256],
            text.components(separatedBy: "GO2_RECORDED_CAPTURE_VERIFIED").count == 4,
            text.contains(containerMarker),
            text.components(separatedBy: "GO2_RECORDED_KERNEL_CONTAINER_VERIFIED").count == 2
        else {
            throw Failure.invalid("recorded kernel/native/OCI comparison did not complete: \(name)")
        }
    }

    private static func matches(_ pattern: String, in text: String) throws -> [String] {
        let expression = try NSRegularExpression(pattern: pattern)
        let range = NSRange(text.startIndex..<text.endIndex, in: text)
        return expression.matches(in: text, range: range).compactMap { match in
            guard match.numberOfRanges > 1, let range = Range(match.range(at: 1), in: text) else {
                return nil
            }
            return String(text[range])
        }
    }

    private static func readLog(_ url: URL) throws -> String {
        let descriptor = open(url.path, O_RDONLY | O_NOFOLLOW | O_CLOEXEC)
        guard descriptor >= 0 else { throw Failure.systemCall("open replay log", errno) }
        defer { _ = close(descriptor) }

        var info = stat()
        guard fstat(descriptor, &info) == 0 else {
            throw Failure.systemCall("stat replay log", errno)
        }
        guard (info.st_mode & S_IFMT) == S_IFREG,
            info.st_size > 0,
            info.st_size <= 64 * 1024 * 1024
        else {
            throw Failure.invalid(
                "replay log must be a non-empty regular file no larger than 64 MiB"
            )
        }

        var bytes = [UInt8]()
        bytes.reserveCapacity(Int(info.st_size))
        var buffer = [UInt8](repeating: 0, count: 64 * 1024)
        while true {
            let count = buffer.withUnsafeMutableBytes { rawBuffer in
                read(descriptor, rawBuffer.baseAddress, rawBuffer.count)
            }
            if count > 0 {
                bytes.append(contentsOf: buffer.prefix(count))
                guard bytes.count <= 64 * 1024 * 1024 else {
                    throw Failure.invalid("replay log grew beyond 64 MiB while reading")
                }
            } else if count == 0 {
                break
            } else if errno != EINTR {
                throw Failure.systemCall("read replay log", errno)
            }
        }
        return String(decoding: bytes, as: UTF8.self)
    }
}
