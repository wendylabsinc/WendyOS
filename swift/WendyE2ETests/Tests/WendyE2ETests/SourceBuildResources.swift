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
            try await resources.check(home: URL(fileURLWithPath: home), cleanup: cleanup) { argv in
                let result = try await cli.run(
                    executable: "/usr/bin/env",
                    arguments: argv,
                    timeoutSeconds: 60,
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
    private var ports: [Int] = []

    init(app: String, scope: Scope) throws {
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
        let builds = ["docker", "buildx", "ls", "--format", "{{.Name}}"]
        let images = ["docker", "image", "ls", "--format", "{{.Repository}}:{{.Tag}}"]
        let containers = ["docker", "ps", "-a", "--format", "{{.Names}}"]
        let volumes = ["docker", "volume", "ls", "-q"]
        let removeBuilder = ["docker", "buildx", "rm"]
        let removeContainer = ["docker", "container", "rm", "--force"]
        let removeVolume = ["docker", "volume", "rm"]
        let removeImage = ["docker", "image", "rm"]
        if stagefile {
            let services = ["api", "worker", "extra"]
            let node = "buildx_buildkit_" + app + "0"
            groups = [
                Group(
                    list: containers,
                    remove: removeContainer,
                    names: Set(services.map { app + "-check-" + $0 })
                ),
                Group(
                    list: images,
                    remove: removeImage,
                    names: Set(services.map { app + "-" + $0 + ":latest" })
                ),
                Group(list: builds, remove: removeBuilder, names: [app]),
                Group(list: containers, remove: removeContainer, names: [node]),
                Group(list: volumes, remove: removeVolume, names: [node + "_state"]),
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
        case .stagefile: return
        }
        let builders: Set<String> = [app, app + "-oci", app + "-mtls"]
        let nodes = Set(builders.map { "buildx_buildkit_" + $0 + "0" })
        let ctr = ["ctr", "-n", "default"]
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
                    list: ctr + ["tasks", "ls", "-q"],
                    remove: ctr + ["tasks", "rm", "--force"],
                    names: apps
                )
            )
            groups.append(
                Group(
                    list: ctr + ["containers", "ls", "-q"],
                    remove: ctr + ["containers", "rm"],
                    names: apps
                )
            )
        }
        groups.append(Group(list: builds, remove: removeBuilder, names: builders))
        groups.append(
            Group(
                list: ctr + ["images", "ls", "-q"],
                remove: ctr + ["images", "rm"],
                names: tags,
                matchLastComponent: !strictImages
            )
        )
        groups.append(
            Group(list: images, remove: removeImage, names: tags, matchLastComponent: !strictImages)
        )
        if !services {
            groups.append(Group(list: ctr + ["containers", "ls", "-q"], remove: nil, names: apps))
        }
        groups.append(
            Group(list: containers, remove: strictImages ? removeContainer : nil, names: nodes)
        )
        groups.append(
            Group(
                list: volumes,
                remove: strictImages ? removeVolume : nil,
                names: Set(nodes.map { $0 + "_state" })
            )
        )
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
            for port in ports {
                do { try Self.checkPort(port) } catch { failures.append("port \(port): \(error)") }
            }
            guard failures.isEmpty else { throw AppTerminalError(failures.joined(separator: "\n")) }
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
