#if os(Linux) || os(macOS)
    import Foundation
    import WendyE2ETesting

    /// Stages only the immutable CPU fixture and ELF closure, before any isolated role starts.
    enum LocalChatPreparation {
        typealias Command =
            @Sendable (String, [String], [String: String]?) async throws -> WendyE2EShellResult

        static let payloadSize = 463_257_600
        static let payloadSHA256 =
            "b939da40455b5a12d33edb899fc964e287fe7bf655bd85867af7a16c192ea0f1"
        static let modelDigest = "a8b0c51577010a279d933d14c2a8ab4b268079d44c5c8830c0a93900f1827c67"

        static func directory(_ path: URL, mode: Int = 0o755) throws {
            try LocalChatWire.require(
                path.path == path.resolvingSymlinksInPath().path,
                "Redirected fixture directory"
            )
            try FileManager.default.createDirectory(at: path, withIntermediateDirectories: true)
            let attributes = try FileManager.default.attributesOfItem(atPath: path.path)
            try LocalChatWire.require(
                attributes[.type] as? FileAttributeType == .typeDirectory,
                "Fixture path is not a directory"
            )
            try FileManager.default.setAttributes(
                [.posixPermissions: mode],
                ofItemAtPath: path.path
            )
        }

        static func write(_ data: Data, to path: URL, mode: Int = 0o644) throws {
            try data.write(to: path, options: .withoutOverwriting)
            try FileManager.default.setAttributes(
                [.posixPermissions: mode],
                ofItemAtPath: path.path
            )
        }

        static func children(_ path: URL) throws -> [URL] {
            try FileManager.default.contentsOfDirectory(
                at: path,
                includingPropertiesForKeys: [.isSymbolicLinkKey, .isDirectoryKey]
            )
        }

        static func tree(_ path: URL) throws -> [URL] {
            var result = [path]
            for child in try children(path) {
                let values = try child.resourceValues(forKeys: [
                    .isSymbolicLinkKey, .isDirectoryKey,
                ])
                if values.isDirectory == true && values.isSymbolicLink != true {
                    result += try tree(child)
                } else {
                    result.append(child)
                }
            }
            return result
        }

        static func checked(
            _ executable: String,
            _ arguments: [String],
            environment: [String: String]? = nil,
            run: Command
        ) async throws -> WendyE2EShellResult {
            let result = try await run(executable, arguments, environment)
            try result.requireSuccess()
            return result
        }

        static func stage(roles: URL, payload: URL, binary: URL, run: Command) async throws {
            let manager = FileManager.default
            try LocalChatWire.require(
                roles.path == roles.resolvingSymlinksInPath().path,
                "Redirected role root"
            )
            try LocalChatWire.require(try children(roles).isEmpty, "Role root must start empty")
            let server = roles.appendingPathComponent("server")
            let client = roles.appendingPathComponent("client")
            for (root, home, uid) in [(server, "model", "45191"), (client, "chat", "45192")] {
                try directory(root)
                for name in [
                    "bin", "dev", "etc", "home", "lib", "proc", "project", "tmp", "home/" + home,
                ] {
                    try directory(root.appendingPathComponent(name))
                }
                for name in ["tmp", "home/" + home] {
                    let path = root.appendingPathComponent(name)
                    _ = try await checked("/usr/bin/chown", [uid + ":" + uid, path.path], run: run)
                    try manager.setAttributes([.posixPermissions: 0o700], ofItemAtPath: path.path)
                }
                for (name, minor) in [
                    ("null", "3"), ("zero", "5"), ("random", "8"), ("urandom", "9"),
                ] {
                    let path = root.appendingPathComponent("dev/" + name)
                    _ = try await checked(
                        "/usr/bin/mknod",
                        ["-m", "666", path.path, "c", "1", minor],
                        run: run
                    )
                    try manager.setAttributes([.posixPermissions: 0o666], ofItemAtPath: path.path)
                }
                try write(
                    Data("127.0.0.1 localhost\n".utf8),
                    to: root.appendingPathComponent("etc/hosts")
                )
                try write(
                    Data("\(home):x:\(uid):\(uid)::/home/\(home):/bin/false\n".utf8),
                    to: root.appendingPathComponent("etc/passwd")
                )
            }
            try directory(server.appendingPathComponent("tasks"))
            for name in ["self", "thread-self", "1"] {
                try manager.createSymbolicLink(
                    atPath: server.appendingPathComponent("proc/" + name).path,
                    withDestinationPath: "/tasks/" + name
                )
            }
            for name in ["cpuinfo", "meminfo"] {
                try write(Data(), to: server.appendingPathComponent("proc/" + name))
            }
            // Extraction never reads a mutable upstream archive after qualification.
            let sealed = roles.appendingPathComponent("sealed-payload.tar")
            _ = try await checked("/usr/bin/cp", ["--", payload.path, sealed.path], run: run)
            let size = try manager.attributesOfItem(atPath: sealed.path)[.size] as? NSNumber
            try LocalChatWire.require(size?.intValue == payloadSize, "Unexpected CPU payload size")
            let digest = try await checked("/usr/bin/sha256sum", ["--", sealed.path], run: run)
            try LocalChatWire.require(
                digest.stdout.split(whereSeparator: { $0.isWhitespace }).first
                    == Substring(payloadSHA256),
                "Unexpected CPU payload digest"
            )
            // The exact qualified archive is public fixture input, not a journey driver.
            _ = try await checked(
                "/usr/bin/tar",
                ["--no-same-owner", "-xf", sealed.path, "-C", server.path],
                run: run
            )
            try manager.removeItem(at: sealed)
            try directory(server.appendingPathComponent("models/manifests-v2"))
            let copy = client.appendingPathComponent("bin/wendy")
            _ = try await checked("/usr/bin/cp", ["--", binary.path, copy.path], run: run)
            try manager.setAttributes([.posixPermissions: 0o555], ofItemAtPath: copy.path)
            _ = try await checked("/usr/bin/cmp", ["--", binary.path, copy.path], run: run)
            let serverFiles =
                [server.appendingPathComponent("bin/ollama")]
                + (try children(server.appendingPathComponent("lib/ollama")))
            for (root, files) in [(server, serverFiles), (client, [copy])] {
                var libraries: Set<String> = []
                for path in files {
                    let values = try path.resourceValues(forKeys: [.isSymbolicLinkKey])
                    if values.isSymbolicLink == true { continue }
                    let file = try FileHandle(forReadingFrom: path)
                    let magic = try file.read(upToCount: 4)
                    try file.close()
                    guard magic == Data([0x7f, 0x45, 0x4c, 0x46]) else { continue }
                    let result = try await run(
                        "/usr/bin/ldd",
                        [path.path],
                        [
                            "PATH": "/usr/bin:/bin", "LC_ALL": "C",
                            "LD_LIBRARY_PATH": root.appendingPathComponent("lib/ollama").path,
                        ]
                    )
                    if !result.status.isSuccess
                        && (result.stdout + result.stderr).contains("not a dynamic executable")
                    {
                        continue
                    }
                    try result.requireSuccess()
                    for line in result.stdout.split(separator: "\n") {
                        let words = line.split(whereSeparator: { $0.isWhitespace })
                        guard let first = words.first, !first.hasPrefix("linux-vdso") else {
                            continue
                        }
                        let source = words.count > 2 && words[1] == "=>" ? words[2] : first
                        if source.hasPrefix(root.path + "/") { continue }
                        let resolved = URL(fileURLWithPath: String(source))
                            .resolvingSymlinksInPath()
                            .path
                        try LocalChatWire.require(
                            source.hasPrefix("/") && resolved.hasPrefix("/usr/lib/"),
                            "Unexpected ELF dependency: \(line)"
                        )
                        libraries.insert(String(source))
                    }
                }
                for source in libraries.sorted() {
                    let destination = root.appendingPathComponent(String(source.dropFirst()))
                    try directory(destination.deletingLastPathComponent())
                    _ = try await checked(
                        "/usr/bin/cp",
                        ["--", source, destination.path],
                        run: run
                    )
                    try manager.setAttributes(
                        [.posixPermissions: 0o555],
                        ofItemAtPath: destination.path
                    )
                }
                // The outer umask remains private; only immutable in-role paths become readable.
                for path in try tree(root) {
                    let values = try path.resourceValues(forKeys: [
                        .isSymbolicLinkKey, .isDirectoryKey,
                    ])
                    if values.isSymbolicLink == true { continue }
                    let attributes = try manager.attributesOfItem(atPath: path.path)
                    if (attributes[.ownerAccountID] as? NSNumber)?.intValue != 0 { continue }
                    guard
                        values.isDirectory == true
                            || attributes[.type] as? FileAttributeType == .typeRegular
                    else { continue }
                    let mode = (attributes[.posixPermissions] as? NSNumber)?.intValue ?? 0
                    let executable = values.isDirectory == true || mode & 0o111 != 0
                    try manager.setAttributes(
                        [.posixPermissions: executable ? 0o555 : 0o444],
                        ofItemAtPath: path.path
                    )
                }
            }
        }
    }

#endif
