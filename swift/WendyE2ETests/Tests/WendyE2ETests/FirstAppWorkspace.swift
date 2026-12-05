import Foundation
import WendyE2ETesting
import WendyE2EWorkspace

#if os(macOS)
    import Darwin
#elseif os(Linux)
    import Glibc
    import CoreFoundation
    #if canImport(CDispatch)
        import CDispatch
    #endif
#endif

enum FirstAppWorkspace {
    static func local(_ cli: WendyE2ESession) -> Bool {
        #if os(macOS) || os(Linux)
            cli.machine.isLocal && cli.machine.os == .current
        #else
            false
        #endif
    }

    /// The harness materializes and, when requested, resets HOME on the first command.
    static func withRoot<Result>(
        _ cli: WendyE2ESession,
        _ body: (AppsFixtureFiles.Directory, URL) throws -> Result
    ) async throws -> Result {
        guard local(cli), let home = cli.env["HOME"], let work = cli.workingDirectory,
            work == home + "/work"
        else { throw AppTerminalError("Expected the local CLI scenario workspace") }
        try await cli.sh(":")
        return try AppsFixtureFiles.withDirectory(cli, path: home) { root in
            try root.subdirectory("work") { try body($0, URL(fileURLWithPath: work)) }
        }
    }

    static func read(_ cli: WendyE2ESession, path: String) async throws -> String {
        if local(cli) {
            return try await withRoot(cli) { files, _ in
                guard let text = String(data: try files.read(path, limit: Int.max), encoding: .utf8)
                else {
                    throw AppTerminalError("Expected UTF-8 project text")
                }
                return text
            }
        }
        return try await LocalCLIAssertions.read(cli, path: path)
    }

    static func write(_ cli: WendyE2ESession, path: String, text: String) async throws {
        if local(cli) {
            try await withRoot(cli) { files, _ in
                try files.overwrite(Data(text.utf8), to: path)
            }
        } else {
            try await LocalCLIAssertions.write(cli, path: path, text: text)
        }
    }

    typealias Change = FirstAppChange

    /// An older CLI host applies the original fixture program in its own workspace.
    static func change(_ cli: WendyE2ESession, _ changes: [Change], legacy: String) async throws {
        if local(cli) {
            #if os(macOS) || os(Linux)
                try await withRoot(cli) { files, _ in try files.apply(changes) }
                return
            #endif
        }
        let payload = try JSONEncoder().encode(changes).base64EncodedString()
        let result = try await FirstAppFixture.authoringCommand(
            cli,
            fallback: legacy,
            native: ["edit", payload]
        )
        try result.requireSuccess()
    }

    #if os(macOS) || os(Linux)
        private static func atRoot(_ url: URL, name: String, _ body: (Int32) throws -> Void) throws
        {
            guard !name.isEmpty, !name.contains("/"), name != ".", name != "..",
                !name.utf8.contains(0)
            else {
                throw AppTerminalError("Expected direct project entry")
            }
            let parent = open(url.path, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC)
            guard parent >= 0 else { throw failure() }
            defer { _ = close(parent) }
            try body(parent)
        }

        static func regularMode(_ cli: WendyE2ESession, name: String) async throws -> Int {
            try await withRoot(cli) { _, url in
                var info = stat()
                try atRoot(url, name: name) { fd in
                    guard fstatat(fd, name, &info, AT_SYMLINK_NOFOLLOW) == 0,
                        AppsFixtureFiles.isRegular(info.st_mode)
                    else {
                        throw AppTerminalError("Expected regular workspace file")
                    }
                }
                return Int(info.st_mode & 0o7777)
            }
        }
    #endif

    #if os(macOS) || os(Linux)
        static func snapshot(_ cli: WendyE2ESession) async throws -> String {
            try await withRoot(cli) { files, _ in try files.snapshot() }
        }

        private static func failure() -> POSIXError { POSIXError(.init(rawValue: errno) ?? .EIO) }
    #endif
}
