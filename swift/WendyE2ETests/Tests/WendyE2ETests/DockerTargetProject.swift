import Foundation

#if os(macOS)
    import Darwin
#elseif os(Linux)
    #if canImport(CDispatch)
        import CDispatch
    #endif
    import CoreFoundation
    import Glibc
#endif

/// Only immutable names from this instance may designate host files or Docker resources.
struct DockerTargetProject: Sendable {
    enum Kind: String {
        case docker = "e2e-docker-"
        case llb = "e2e-llb-"
    }
    let kind: Kind
    let root: URL
    let app: String
    let identity: [UInt64]
    var project: URL { root.appendingPathComponent("project") }
    var environment: [String] {
        (kind == .llb ? ["WENDY_BUILDX_BUILDER=" + app] : []) + [
            "DOCKER_CONFIG=\(root.path)/docker-config", "BUILDX_CONFIG=\(root.path)/buildx",
            "WENDY_CONFIG_DIR=\(root.path)/config", "XDG_CACHE_HOME=\(root.path)/cache",
            "WENDY_RUN_NO_CLOUD_FALLBACK=1", "WENDY_ANALYTICS=false", "WENDY_NO_UPDATE_CHECK=1",
            "WENDY_SECRET_STORE=file", "CI=1", "NO_COLOR=1",
        ]
    }

    init(work: URL, kind: Kind = .docker) throws {
        self.kind = kind
        app = kind.rawValue + UUID().uuidString.lowercased()
        _ = try Self.directoryIdentity(work)
        root = work.appendingPathComponent(app)
        try Self.makeDirectory(root)
        identity = try Self.directoryIdentity(root)
    }

    func prepareDirectories() throws {
        try checkRoot()
        try AuthoringDirectory.createConfig(root.appendingPathComponent("config"))
        for name in ["docker-config", "buildx", "cache", "project"] {
            try Self.makeDirectory(root.appendingPathComponent(name))
        }
    }

    func populate() throws {
        try prepareDirectories()
        let recipe = """
            FROM \(DockerTargetContract.base)
            WORKDIR /app
            LABEL \(DockerTargetContract.label)="\(app)"
            COPY main.py .
            ENTRYPOINT ["python3", "-u", "main.py"]
            CMD []

            """
        for (name, data) in [
            ("Dockerfile", Data(recipe.utf8)),
            (
                "wendy.json",
                try JSONEncoder().encode(["appId": app, "version": "1.0.0", "language": "python"])
            ),
            ("unrelated.txt", Data("user content must survive the developer loop\n".utf8)),
            ("main.py", DockerTargetContract.source(app: app, revision: "first")),
        ] {
            try data.write(to: project.appendingPathComponent(name), options: .withoutOverwriting)
        }
    }

    struct File: Equatable, Sendable {
        let contents: Data
        let mode: UInt16
    }

    func read(_ url: URL) throws -> File {
        try checkRoot()
        _ = try Self.directoryIdentity(project)
        #if os(macOS) || os(Linux)
            let fd = open(url.path, O_RDONLY | O_NONBLOCK | O_NOFOLLOW)
            guard fd >= 0 else { throw AppTerminalError("Cannot open " + url.lastPathComponent) }
            let handle = FileHandle(fileDescriptor: fd, closeOnDealloc: true)
            defer { try? handle.close() }
            var st = stat()
            guard fstat(fd, &st) == 0, st.st_mode & S_IFMT == S_IFREG,
                st.st_uid == geteuid(), st.st_nlink == 1
            else { throw AppTerminalError("Expected owned regular file " + url.lastPathComponent) }
            return File(
                contents: try handle.readToEnd() ?? Data(),
                mode: UInt16(st.st_mode & 0o7777)
            )
        #else
            throw AppTerminalError("POSIX fixture required")
        #endif
    }

    func inputs() throws -> [File] {
        try ["Dockerfile", "wendy.json", "unrelated.txt"].map {
            try read(project.appendingPathComponent($0))
        }
    }

    func edit(expectedInputs: [File]) throws {
        let path = project.appendingPathComponent("main.py")
        guard try inputs() == expectedInputs,
            try read(path).contents == DockerTargetContract.source(app: app, revision: "first")
        else { throw AppTerminalError("Project changed before source edit") }
        try DockerTargetContract.source(app: app, revision: "second").write(
            to: path,
            options: .atomic
        )
    }

    func remove() throws {
        try checkRoot()
        try FileManager.default.removeItem(at: root)
    }

    func checkRoot() throws {
        guard try Self.directoryIdentity(root) == identity else {
            throw AppTerminalError("Docker fixture root replaced")
        }
    }

    private static func makeDirectory(_ url: URL) throws {
        #if os(macOS) || os(Linux)
            guard mkdir(url.path, 0o700) == 0 else {
                throw POSIXError(.init(rawValue: errno) ?? .EIO)
            }
        #else
            throw AppTerminalError("POSIX fixture required")
        #endif
    }

    private static func directoryIdentity(_ url: URL) throws -> [UInt64] {
        #if os(macOS) || os(Linux)
            var st = stat()
            guard url.resolvingSymlinksInPath().path == url.path, lstat(url.path, &st) == 0,
                st.st_uid == geteuid(), st.st_mode & S_IFMT == S_IFDIR
            else { throw AppTerminalError("Expected owned directory " + url.lastPathComponent) }
            return [UInt64(st.st_dev), UInt64(st.st_ino)]
        #else
            throw AppTerminalError("POSIX fixture required")
        #endif
    }
}
