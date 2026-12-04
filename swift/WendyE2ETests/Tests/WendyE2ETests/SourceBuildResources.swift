import Foundation
import WendyE2ETesting

#if os(macOS)
    import Darwin
#elseif os(Linux)
    import Glibc
#endif

/// Resources owned by one local build fixture. Preflight only observes. Teardown
/// tries every independent group and verifies removal against fresh inventories.
struct SourceBuildResources {
    enum Scope: Sendable {
        case single
        case pair(port: Int, peerPort: Int)
        case nativeLayers(port: Int, peerPort: Int)
        case serviceRecovery(port: Int, peerPort: Int)
        case stagefile
        case http(HTTPBuildResources.Project, port: Int)
    }

    private struct Group {
        let list: [String]
        let remove: [String]?
        let names: Set<String>
        var matchLastComponent = false

        func owned(in output: String) -> [String] {
            output.split(whereSeparator: \.isNewline).map(String.init).filter {
                let key =
                    matchLastComponent
                    ? String($0.split(separator: "/", omittingEmptySubsequences: false).last ?? "")
                    : $0
                return names.contains(key)
            }
        }
    }

    static func check(_ cli: WendyE2ESession, app: String, scope: Scope, cleanup: Bool) async throws
    {
        #if os(macOS) || os(Linux)
            guard cli.machine.isLocal, cli.machine.os == .current,
                let home = cli.env["HOME"], home.hasPrefix("/"), home != "/"
            else {
                throw AppTerminalError("Expected the local CLI scenario HOME for build resources")
            }
            let resources = try Self(app: app, scope: scope)
            if resources.usesHTTPObserver { try HTTPDockerSocket.requireLocalPeer(cli) }
            try await resources.check(home: URL(fileURLWithPath: home), cleanup: cleanup) { argv in
                let result = try await cli.run(
                    executable: "/usr/bin/env",
                    arguments: (resources.usesHTTPObserver
                        ? ["DOCKER_HOST=unix:///run/docker.sock"] : []) + argv,
                    timeoutSeconds: argv.first == "ss" ? 5 : 60,
                    requireUTF8: true
                )
                guard result.status.isSuccess else {
                    throw AppTerminalError("\(result.status): \(result.readableStderr)")
                }
                return result.stdout
            }
        #else
            throw AppTerminalError("Local build resource checks require POSIX")
        #endif
    }

    private let app: String
    private var groups: [Group] = []
    private var usesHTTPObserver = false
    private var ports: [Int] = []

    private enum Command {
        static let builds = ["docker", "buildx", "ls", "--format", "{{.Name}}"]
        static let images = ["docker", "image", "ls", "--format", "{{.Repository}}:{{.Tag}}"]
        static let containers = ["docker", "ps", "-a", "--format", "{{.Names}}"]
        static let volumes = ["docker", "volume", "ls", "-q"]
        static let removeBuilder = ["docker", "buildx", "rm"]
        static let removeContainer = ["docker", "container", "rm", "--force"]
        static let removeVolume = ["docker", "volume", "rm"]
        static let removeImage = ["docker", "image", "rm"]
        static let ctr = ["ctr", "-n", "default"]
    }

    init(app: String, scope: Scope) throws {
        if case .http(let project, let port) = scope {
            self = try Self(httpApp: app, project: project, port: port)
            return
        }
        self.app = app
        let stagefile: Bool
        if case .stagefile = scope { stagefile = true } else { stagefile = false }
        let prefix = stagefile ? "e2e-stage-" : "e2e-src-"
        let suffix = app.dropFirst(prefix.count)
        guard app.hasPrefix(prefix), !suffix.isEmpty,
            suffix.utf8.allSatisfy({
                (97...122).contains($0) || (48...57).contains($0) || $0 == 45
            })
        else { throw AppTerminalError("Expected a fixture-scoped build app name") }
        if stagefile {
            let services = ["api", "worker", "extra"]
            let node = "buildx_buildkit_" + app + "0"
            groups = [
                Group(
                    list: Command.containers,
                    remove: Command.removeContainer,
                    names: Set(services.map { app + "-check-" + $0 })
                ),
                Group(
                    list: Command.images,
                    remove: Command.removeImage,
                    names: Set(services.map { app + "-" + $0 + ":latest" })
                ),
                Group(list: Command.builds, remove: Command.removeBuilder, names: [app]),
                Group(list: Command.containers, remove: Command.removeContainer, names: [node]),
                Group(
                    list: Command.volumes,
                    remove: Command.removeVolume,
                    names: [node + "_state"]
                ),
            ]
            return
        }

        var apps: Set<String> = [app]
        var strictImages = false
        var services = false
        switch scope {
        case .single: break
        case .pair(let port, let peer), .nativeLayers(let port, let peer),
            .serviceRecovery(let port, let peer):
            guard (1...65535).contains(port), (1...65535).contains(peer) else {
                throw AppTerminalError("Expected valid fixture ports")
            }
            apps.insert(app + "-peer")
            ports = [port, peer]
            switch scope {
            case .nativeLayers, .serviceRecovery:
                strictImages = true
                guard port != peer else {
                    throw AppTerminalError("Expected distinct fixture ports")
                }
            default: break
            }
            if case .serviceRecovery = scope {
                guard UUID(uuidString: String(suffix))?.uuidString.lowercased() == String(suffix),
                    port <= 65533, peer != port + 1, peer != port + 2
                else {
                    throw AppTerminalError(
                        "Expected a UUID-scoped service group and four distinct ports"
                    )
                }
                services = true
                ports += [port + 1, port + 2]
            }
        case .stagefile, .http: return
        }
        let builders: Set<String> = [app, app + "-oci", app + "-mtls"]
        let nodes = Set(builders.map { "buildx_buildkit_" + $0 + "0" })
        var tags = Set(apps.map { $0 + ":latest" })
        if strictImages { tags.formUnion(tags.map { "docker.io/library/" + $0 }) }
        if services {
            for role in ["api", "backend", "worker"] {
                apps.insert(app + "_" + role)
                let tag = app + "-" + role + ":latest"
                tags.formUnion([tag, "docker.io/library/" + tag, "localhost:5000/" + tag])
            }
            groups.append(
                Group(
                    list: Command.ctr + ["tasks", "ls", "-q"],
                    remove: Command.ctr + ["tasks", "rm", "--force"],
                    names: apps
                )
            )
            groups.append(
                Group(
                    list: Command.ctr + ["containers", "ls", "-q"],
                    remove: Command.ctr + ["containers", "rm"],
                    names: apps
                )
            )
        }
        groups.append(Group(list: Command.builds, remove: Command.removeBuilder, names: builders))
        groups.append(
            Group(
                list: Command.ctr + ["images", "ls", "-q"],
                remove: Command.ctr + ["images", "rm"],
                names: tags,
                matchLastComponent: !strictImages
            )
        )
        groups.append(
            Group(
                list: Command.images,
                remove: Command.removeImage,
                names: tags,
                matchLastComponent: !strictImages
            )
        )
        if !services {
            groups.append(
                Group(list: Command.ctr + ["containers", "ls", "-q"], remove: nil, names: apps)
            )
        }
        groups.append(
            Group(
                list: Command.containers,
                remove: strictImages ? Command.removeContainer : nil,
                names: nodes
            )
        )
        groups.append(
            Group(
                list: Command.volumes,
                remove: strictImages ? Command.removeVolume : nil,
                names: Set(nodes.map { $0 + "_state" })
            )
        )
    }

    /// Legacy attached runs keep their cache inside the separately claimed project root.
    init(resourceApp app: String, multiservice: Bool) throws {
        self.app = app
        let suffix = String(app.dropFirst("e2e-res-".count))
        guard app.hasPrefix("e2e-res-"), UUID(uuidString: suffix)?.uuidString.lowercased() == suffix
        else { throw AppTerminalError("Expected the UUID-scoped resource app") }
        let services = multiservice ? ["api", "db"] : []
        let ids = Set([app] + services.map { app + "_" + $0 })
        let repos = multiservice ? services.map { app + "-" + $0 } : [app]
        let tags = Set(
            ["", "localhost:5000/", "docker.io/library/"].flatMap { prefix in
                repos.map { prefix + $0 + ":latest" }
            }
        )
        let builders = [app, app + "-oci", app + "-mtls"]
        let nodes = builders.map { "buildx_buildkit_" + $0 + "0" }
        let ctr = HTTPAppFixture.managedContainerd
        groups = [
            Group(
                list: ctr + ["tasks", "ls", "-q"],
                remove: ctr + ["tasks", "rm", "--force"],
                names: ids
            ),
            Group(
                list: ctr + ["containers", "ls", "-q"],
                remove: ctr + ["containers", "rm"],
                names: ids
            ),
            Group(
                list: ctr + ["images", "ls", "-q"],
                remove: ctr + ["images", "rm"],
                names: tags
            ),
            Group(list: Command.images, remove: Command.removeImage, names: tags),
            Group(list: Command.builds, remove: Command.removeBuilder, names: Set(builders)),
            Group(list: Command.containers, remove: Command.removeContainer, names: Set(nodes)),
            Group(
                list: Command.volumes,
                remove: Command.removeVolume,
                names: Set(nodes.map { $0 + "_state" })
            ),
        ]
    }

    private init(httpApp app: String, project: HTTPBuildResources.Project, port: Int) throws {
        self.app = app
        usesHTTPObserver = true
        let suffix = String(app.dropFirst(4))
        guard app.hasPrefix("e2e-"), UUID(uuidString: suffix)?.uuidString.lowercased() == suffix
        else {
            throw AppTerminalError("Expected a UUID-scoped HTTP build app name")
        }
        let roles: [String]
        let matchLastComponent: Bool
        switch project {
        case .single:
            roles = []
            ports = [port]
            matchLastComponent = true
        case .serviceHooks(let slow):
            roles = ["fast", "slow"]
            ports = [port, slow]
            matchLastComponent = true
        case .composeArguments(let reporter):
            roles = ["greeter", "reporter"]
            ports = [port, reporter]
            matchLastComponent = false
        }
        guard ports.allSatisfy({ (1...65535).contains($0) }) else {
            throw AppTerminalError("Expected valid HTTP build ports")
        }
        let names = roles.isEmpty ? [app] : roles.map { app + "_" + $0 }
        let tags = roles.isEmpty ? [app + ":latest"] : roles.map { app + "-" + $0 + ":latest" }
        let prefixes = matchLastComponent ? [""] : ["", "localhost:5000/", "docker.io/library/"]
        let refs = Set(prefixes.flatMap { prefix in tags.map { prefix + $0 } })
        let builders = [app, app + "-oci", app + "-mtls"]
        let nodes = builders.map { "buildx_buildkit_" + $0 + "0" }
        groups = [
            Group(list: Command.builds, remove: Command.removeBuilder, names: Set(builders)),
            Group(
                list: Command.ctr + ["tasks", "ls", "-q"],
                remove: Command.ctr + ["tasks", "rm", "--force"],
                names: Set(names)
            ),
            Group(
                list: Command.ctr + ["containers", "ls", "-q"],
                remove: Command.ctr + ["containers", "rm"],
                names: Set(names)
            ),
            Group(
                list: Command.ctr + ["images", "ls", "-q"],
                remove: Command.ctr + ["images", "rm"],
                names: refs,
                matchLastComponent: matchLastComponent
            ),
            Group(
                list: Command.images,
                remove: Command.removeImage,
                names: refs,
                matchLastComponent: matchLastComponent
            ),
            Group(list: Command.containers, remove: Command.removeContainer, names: Set(nodes)),
            Group(
                list: Command.volumes,
                remove: Command.removeVolume,
                names: Set(nodes.map { $0 + "_state" })
            ),
        ]
    }

    #if os(macOS) || os(Linux)
        func check(home: URL, cleanup: Bool, run: ([String]) async throws -> String) async throws {
            var failures: [String] = []
            let cache = home.appendingPathComponent("cache-" + app)
            if cleanup {
                do {
                    if let type = try cacheType(cache) {
                        guard type == .typeDirectory else {
                            throw AppTerminalError(
                                "Refusing to remove non-directory cache \(cache.path)"
                            )
                        }
                        try FileManager.default.removeItem(at: cache)
                    }
                } catch { failures.append("remove cache \(cache.path): \(error)") }
            }
            do {
                if try cacheType(cache) != nil {
                    failures.append("unexpected cache: \(cache.path)")
                }
            } catch { failures.append("inspect cache \(cache.path): \(error)") }

            failures += await reconcileGroups(cleanup: cleanup, run: run)
            for port in ports {
                do {
                    if usesHTTPObserver {
                        let sockets = try await run(["ss", "-Hltn", "sport = :" + String(port)])
                        guard sockets.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else {
                            throw AppTerminalError("HTTP listener remains on port " + String(port))
                        }
                    } else {
                        try Self.checkPort(port)
                    }
                } catch { failures.append("port \(port): \(error)") }
            }
            guard failures.isEmpty else { throw AppTerminalError(failures.joined(separator: "\n")) }
        }

        func reconcileGroups(
            cleanup: Bool,
            run: ([String]) async throws -> String
        ) async -> [String] {
            var failures: [String] = []
            for group in groups {
                do {
                    var found = group.owned(in: try await run(group.list))
                    if cleanup, !found.isEmpty, let remove = group.remove {
                        for name in found {
                            do { _ = try await run(remove + [name]) } catch {
                                failures.append(
                                    "remove \(name) with \(remove.joined(separator: " ")): \(error)"
                                )
                            }
                        }
                        found = group.owned(in: try await run(group.list))
                    }
                    if !found.isEmpty {
                        failures.append("unexpected resources in \(group.list): \(found)")
                    }
                } catch {
                    failures.append("list with \(group.list.joined(separator: " ")): \(error)")
                }
            }
            return failures
        }

        private func cacheType(_ url: URL) throws -> FileAttributeType? {
            do {
                let info = try FileManager.default.attributesOfItem(atPath: url.path)
                guard let type = info[.type] as? FileAttributeType else {
                    throw AppTerminalError("Unknown cache file type")
                }
                return type
            } catch let error as CocoaError
                where error.code == .fileReadNoSuchFile || error.code == .fileNoSuchFile
            {
                return nil
            }
        }

        private static func checkPort(_ port: Int) throws {
            #if os(Linux)
                let fd = socket(AF_INET, Int32(SOCK_STREAM.rawValue), 0)
            #else
                let fd = socket(AF_INET, SOCK_STREAM, 0)
            #endif
            guard fd >= 0 else { throw AppTerminalError("socket errno \(errno)") }
            defer { _ = close(fd) }
            var reuse: Int32 = 1
            guard
                setsockopt(
                    fd,
                    SOL_SOCKET,
                    SO_REUSEADDR,
                    &reuse,
                    socklen_t(MemoryLayout.size(ofValue: reuse))
                ) == 0
            else {
                throw AppTerminalError("SO_REUSEADDR errno \(errno)")
            }
            var address = sockaddr_in()
            address.sin_family = sa_family_t(AF_INET)
            address.sin_port = UInt16(port).bigEndian
            let status = withUnsafePointer(to: &address) { ptr in
                ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                    bind(fd, $0, socklen_t(MemoryLayout<sockaddr_in>.size))
                }
            }
            guard status == 0 else { throw AppTerminalError("bind errno \(errno)") }
        }
    #endif
}
