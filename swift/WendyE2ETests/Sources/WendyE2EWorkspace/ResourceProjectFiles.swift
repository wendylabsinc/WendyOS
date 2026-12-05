#if os(macOS) || os(Linux)
    import Foundation
    #if os(macOS)
        import Darwin
    #else
        import Glibc
        import CoreFoundation
        #if canImport(CDispatch)
            import CDispatch
        #endif
    #endif

    /// File operations shared with the physical-target Python run/remove adapter.
    package struct ResourceProjectFiles {
        package enum Action: String { case target, prepare, authorize, cleanup, release }

        let name, app, selector, token, repository: String

        package init(
            name: String,
            app: String,
            selector: String,
            token: String,
            repository: String
        ) throws {
            let uuid = String(app.dropFirst("e2e-res-".count))
            guard ["python-resources", "python-multiservice-resources"].contains(name),
                app.hasPrefix("e2e-res-"), UUID(uuidString: uuid)?.uuidString.lowercased() == uuid,
                token.utf8.count == 32,
                token.utf8.allSatisfy({ (48...57).contains($0) || (97...102).contains($0) }),
                repository.hasPrefix("/"), !repository.split(separator: "/").contains(".."),
                (ProcessInfo.processInfo.environment["WENDY_AGENT_SOCKET"] ?? "").isEmpty
            else { throw WorkspaceFileError.unsafePath }
            self.name = name
            self.app = app
            self.selector = selector
            self.token = token
            self.repository = repository
        }

        package func perform(_ action: Action, expectedAddresses: [String]?) throws -> String {
            let addresses = try PhysicalResourceTarget.addresses(selector)
            let expected: [String: Any] = [
                "token": token, "target": [app, name, selector, false, addresses] as [Any],
            ]
            return try WorkspaceSnapshot.withCurrent { _, cwd in
                if action == .target {
                    return String(decoding: try JSONEncoder().encode(addresses), as: UTF8.self)
                }
                guard addresses == expectedAddresses else { throw WorkspaceFileError.unsafePath }
                let directory = URL(fileURLWithPath: FileManager.default.currentDirectoryPath)
                    .appendingPathComponent(app)
                if action == .prepare {
                    guard mkdirat(cwd, app, 0o700) == 0 else {
                        throw WorkspaceFileError.alreadyExists
                    }
                    do {
                        try JSONSerialization.data(withJSONObject: expected)
                            .write(
                                to: directory.appendingPathComponent("owner.json"),
                                options: .atomic
                            )
                    } catch {
                        guard unlinkat(cwd, app, AT_REMOVEDIR) == 0 else {
                            throw WorkspaceFileError.io
                        }
                        throw error
                    }
                    // Copy failures leave the published claim for scenario teardown.
                    try copyProject(to: directory)
                    return "prepared"
                }
                let dir = openat(cwd, app, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC)
                guard dir >= 0 else {
                    if action == .authorize && errno == ENOENT { return "unclaimed" }
                    throw WorkspaceFileError.unsafePath
                }
                defer { _ = close(dir) }
                let fd = openat(dir, "owner.json", O_RDONLY | O_NOFOLLOW | O_NONBLOCK | O_CLOEXEC)
                guard fd >= 0 else {
                    if action == .authorize && errno == ENOENT { return "unclaimed" }
                    throw WorkspaceFileError.unsafePath
                }
                defer { _ = close(fd) }
                var bytes = Data()
                _ = try WorkspaceFile.read(fd, limit: 65536) { bytes.append($0) }
                guard FixtureJSONSyntax.problem(in: bytes) == nil,
                    let actual = try JSONSerialization.jsonObject(with: bytes) as? [String: Any],
                    let stored = actual["token"] as? String
                else { throw WorkspaceFileError.invalidJSON }
                if action == .authorize && stored != token { return "unclaimed" }
                guard
                    try JSONSerialization.data(withJSONObject: actual, options: .sortedKeys)
                        == JSONSerialization.data(withJSONObject: expected, options: .sortedKeys)
                else { throw WorkspaceFileError.unsafePath }
                if action == .authorize { return "owned" }
                if action == .cleanup { return "clean" }  // Physical mode owns no private engine.
                var opened = stat()
                var named = stat()
                guard fstat(dir, &opened) == 0, fstatat(cwd, app, &named, AT_SYMLINK_NOFOLLOW) == 0,
                    opened.st_dev == named.st_dev, opened.st_ino == named.st_ino
                else { throw WorkspaceFileError.unsafePath }
                try FileManager.default.removeItem(at: directory)
                return "released"
            }
        }

        private func copyProject(to directory: URL) throws {
            let fm = FileManager.default
            let root = URL(fileURLWithPath: repository).resolvingSymlinksInPath()
            let source = root.appendingPathComponent(".github/ci-tests").appendingPathComponent(
                name
            )
            guard source.resolvingSymlinksInPath().path == source.path else {
                throw WorkspaceFileError.unsafePath
            }
            for path in try fm.subpathsOfDirectory(atPath: source.path) {
                let kind =
                    try fm.attributesOfItem(atPath: source.appendingPathComponent(path).path)[.type]
                    as? FileAttributeType
                guard kind == .typeDirectory || kind == .typeRegular else {
                    throw WorkspaceFileError.unsafePath
                }
            }
            let project = directory.appendingPathComponent("project")
            try fm.copyItem(at: source, to: project)
            let path = project.appendingPathComponent("wendy.json")
            let bytes = try Data(contentsOf: path)
            guard FixtureJSONSyntax.problem(in: bytes) == nil,
                var manifest = try JSONSerialization.jsonObject(with: bytes) as? [String: Any],
                manifest["appId"] as? String == "sh.wendy.ci." + name
            else { throw WorkspaceFileError.invalidSource }
            manifest["appId"] = app
            try
                (JSONSerialization.data(
                    withJSONObject: manifest,
                    options: [.prettyPrinted, .sortedKeys]
                ) + Data([10])).write(to: path)
        }
    }
#endif
