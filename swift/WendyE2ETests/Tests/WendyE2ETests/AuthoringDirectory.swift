import Foundation
import WendyE2ETesting

#if os(macOS)
    import Darwin
#elseif os(Linux)
    #if canImport(CDispatch)
        import CDispatch
    #endif
    import CoreFoundation
    import Glibc
#endif

struct AppTerminalError: Error, CustomStringConvertible {
    let description: String
    init(_ message: String) { description = message }
}

actor AuthoringDirectory {
    private var root: URL?
    private var identity: [UInt64] = []

    static func config(in root: String) -> URL {
        URL(fileURLWithPath: root).appendingPathComponent("authoring-config")
    }

    func state() throws -> (root: String, appID: String) {
        guard let root else { throw AppTerminalError("Missing authoring project") }
        return (root.path, root.lastPathComponent)
    }

    func prepare(_ cli: WendyE2ESession, kind: String) throws {
        #if os(macOS) || os(Linux)
            guard let home = cli.env["HOME"], let work = cli.workingDirectory,
                work == home + "/work", ["init", "services"].contains(kind)
            else { throw AppTerminalError("Expected scenario-owned HOME/work") }
            for (path, dir) in [
                (home, true), (work, true), (home + "/.wendy", true),
                (home + "/.wendy/config.json", false),
            ] {
                var info = stat()
                if lstat(path, &info) != 0 {
                    if errno == ENOENT && path != home && path != work { continue }
                    throw AppTerminalError("Cannot inspect authoring directory or config")
                }
                guard info.st_uid == getuid(), info.st_mode & 0o022 == 0,
                    info.st_mode & S_IFMT == (dir ? S_IFDIR : S_IFREG), dir || info.st_nlink == 1
                else { throw AppTerminalError("Unsafe authoring config path") }
            }
            let url = URL(fileURLWithPath: work).appendingPathComponent(
                "project-authoring-" + UUID().uuidString.lowercased()
            )
            guard mkdir(url.path, 0o700) == 0 else {
                throw POSIXError(.init(rawValue: errno) ?? .EIO)
            }
            self.root = url
            self.identity = try Self.directoryIdentity(url)
            try Self.createConfig(Self.config(in: url.path))
            let project = url.appendingPathComponent("project")
            if kind == "init" {
                try FileManager.default.createDirectory(
                    at: project,
                    withIntermediateDirectories: false
                )
            } else {
                let template = CLIAndAgentScenario.repositoryRootDirectoryURL()
                    .appendingPathComponent(".github/ci-tests/python-multiservice")
                try FileManager.default.copyItem(at: template, to: project)
                let file = project.appendingPathComponent("wendy.json")
                let text = try String(contentsOf: file, encoding: .utf8).replacingOccurrences(
                    of: "sh.wendy.ci.python-multiservice",
                    with: url.lastPathComponent
                )
                var manifest = try FirstAppFixture.object(text)
                manifest["future"] =
                    ["keep": "user content", "counter": Int64(9_007_199_254_740_993)]
                    as [String: Any]
                try JSONSerialization.data(withJSONObject: manifest, options: [.prettyPrinted])
                    .write(to: file)
                try FileManager.default.setAttributes(
                    [.posixPermissions: 0o640],
                    ofItemAtPath: file.path
                )
            }
        #else
            throw AppTerminalError("POSIX fixture required")
        #endif
    }

    func remove() throws {
        #if os(macOS) || os(Linux)
            guard let root else { return }
            guard try Self.directoryIdentity(root) == identity else {
                throw AppTerminalError("Authoring root replaced")
            }
            try FileManager.default.removeItem(at: root)
            self.root = nil
        #endif
    }

    static func createConfig(_ url: URL) throws {
        try FileManager.default.createDirectory(
            at: url,
            withIntermediateDirectories: false,
            attributes: [.posixPermissions: 0o700]
        )
        let file = url.appendingPathComponent("config.json")
        try Data(#"{"completionPromptDismissed":true,"analytics":{"enabled":false}}"#.utf8).write(
            to: file,
            options: .withoutOverwriting
        )
        try FileManager.default.setAttributes([.posixPermissions: 0o600], ofItemAtPath: file.path)
    }

    #if os(macOS) || os(Linux)
        private static func directoryIdentity(_ url: URL) throws -> [UInt64] {
            var info = stat()
            guard lstat(url.path, &info) == 0, info.st_uid == getuid(),
                info.st_mode & S_IFMT == S_IFDIR
            else {
                throw AppTerminalError("Missing owned authoring directory")
            }
            return [UInt64(info.st_dev), UInt64(info.st_ino)]
        }
    #endif

    static func observe(_ project: URL) throws -> [String: Any] {
        #if os(macOS) || os(Linux)
            var files = [String: Any]()
            var manifest: Data?
            func walk(_ directory: URL, prefix: String) throws {
                for url in try FileManager.default.contentsOfDirectory(
                    at: directory,
                    includingPropertiesForKeys: nil
                ) {
                    let path = prefix + url.lastPathComponent
                    var info = stat()
                    guard lstat(url.path, &info) == 0 else {
                        throw AppTerminalError("Missing project entry " + path)
                    }
                    var attributes: [String: Any] = [
                        "mode": Int(info.st_mode & 0o7777), "uid": Int(info.st_uid),
                    ]
                    switch info.st_mode & S_IFMT {
                    case S_IFREG:
                        let fd = open(url.path, O_RDONLY | O_NONBLOCK | O_NOFOLLOW)
                        guard fd >= 0 else { throw AppTerminalError("Cannot open " + path) }
                        let handle = FileHandle(fileDescriptor: fd, closeOnDealloc: true)
                        defer { try? handle.close() }
                        var opened = stat()
                        guard fstat(fd, &opened) == 0, opened.st_mode == info.st_mode,
                            opened.st_dev == info.st_dev, opened.st_ino == info.st_ino,
                            opened.st_uid == getuid(), opened.st_nlink == 1
                        else {
                            throw AppTerminalError(
                                "Expected owned single-link project file " + path
                            )
                        }
                        let contents = try handle.readToEnd() ?? Data()
                        attributes["type"] = "file"
                        attributes["links"] = Int(opened.st_nlink)
                        attributes["contents"] = contents
                        if path == "wendy.json" { manifest = contents }
                    case S_IFDIR:
                        attributes["type"] = "directory"
                        try walk(url, prefix: path + "/")
                    case S_IFLNK:
                        attributes["type"] = "symlink"
                        attributes["target"] = try FileManager.default.destinationOfSymbolicLink(
                            atPath: url.path
                        )
                    default: throw AppTerminalError("Unexpected project file type " + path)
                    }
                    files[path] = attributes
                }
            }
            try walk(project, prefix: "")
            guard let manifest, let text = String(data: manifest, encoding: .utf8),
                let attributes = files["wendy.json"] as? [String: Any],
                let mode = attributes["mode"] as? Int
            else { throw AppTerminalError("Missing regular UTF-8 manifest") }
            return [
                "bytes": text, "manifest": try FirstAppFixture.object(text), "mode": mode,
                "files": files,
            ]
        #else
            throw AppTerminalError("POSIX fixture required")
        #endif
    }
}
