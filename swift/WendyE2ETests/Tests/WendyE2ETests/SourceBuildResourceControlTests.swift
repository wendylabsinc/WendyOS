#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    #if os(macOS)
        import Darwin
    #else
        import Glibc
    #endif

    @Suite struct SourceBuildResourceControlTests {
        private let app = "e2e-src-12345678-9abc-4def-8012-3456789abcde"

        private final class Inventory {
            let builders = ["docker", "buildx", "ls", "--format", "{{.Name}}"]
            let agent = ["ctr", "-n", "default", "images", "ls", "-q"]
            let docker = ["docker", "image", "ls", "--format", "{{.Repository}}:{{.Tag}}"]
            let nodes = ["docker", "ps", "-a", "--format", "{{.Names}}"]
            let volumes = ["docker", "volume", "ls", "-q"]
            let containers = ["ctr", "-n", "default", "containers", "ls", "-q"]
            let tasks = ["ctr", "-n", "default", "tasks", "ls", "-q"]
            var rows: [[String]: Set<String>] = [:]
            var faults = Set<[String]>()
            var calls = [[String]]()
            var retained = Set<String>()

            func run(_ argv: [String]) throws -> String {
                calls.append(argv)
                if faults.contains(argv) { throw AppTerminalError("injected command failure") }
                if argv.contains("ls") || argv.contains("ps") {
                    return rows[argv, default: []].sorted().joined(separator: "\n")
                }
                let commands: [[String]: [String]] = [
                    ["docker", "buildx", "rm"]: builders, ["docker", "image", "rm"]: docker,
                    ["ctr", "-n", "default", "images", "rm"]: agent,
                    ["ctr", "-n", "default", "containers", "rm"]: containers,
                    ["ctr", "-n", "default", "tasks", "rm", "--force"]: tasks,
                    ["docker", "container", "rm", "--force"]: nodes,
                    ["docker", "volume", "rm"]: volumes,
                ]
                let group = try #require(commands[Array(argv.dropLast())])
                let name = try #require(argv.last)
                try #require(rows[group, default: []].contains(name))
                if !retained.contains(name) { rows[group]?.remove(name) }
                return ""
            }
        }

        private func temporaryHome() throws -> URL {
            let url = FileManager.default.temporaryDirectory.appendingPathComponent(
                UUID().uuidString
            )
            try FileManager.default.createDirectory(at: url, withIntermediateDirectories: false)
            return url
        }

        @Test func httpScopesPreservePeersAndInspectEveryListenerAfterFailure() async throws {
            let home = try temporaryHome()
            defer { try? FileManager.default.removeItem(at: home) }
            let app = "e2e-11111111-2222-3333-4444-555555555555"
            let projects: [(HTTPBuildResources.Project, [String], Bool)] = [
                (.single, [], false),
                (.serviceHooks(10002), ["fast", "slow"], false),
                (.composeArguments(10002), ["greeter", "reporter"], true),
            ]
            for (project, roles, strict) in projects {
                let inv = Inventory()
                let names = Set(roles.isEmpty ? [app] : roles.map { app + "_" + $0 })
                let tags =
                    roles.isEmpty ? [app + ":latest"] : roles.map { app + "-" + $0 + ":latest" }
                let candidate = try SourceBuildResources(
                    app: app,
                    scope: .http(project, port: 10001)
                )
                let foreign = app + "_web"
                inv.rows[inv.tasks] = names.union([foreign])
                inv.rows[inv.containers] = names.union([foreign])
                let allowed = Set(
                    tags.flatMap { [$0, "localhost:5000/" + $0, "docker.io/library/" + $0] }
                )
                let otherRegistry = Set(tags.map { "other.example/" + $0 })
                let peer: Set<String> = [app + "-peer:latest", tags[0] + "-peer"]
                inv.rows[inv.agent] = allowed.union(otherRegistry).union(peer)
                inv.rows[inv.docker] = inv.rows[inv.agent]
                inv.rows[inv.builders] = [app]
                let original = inv.rows
                var listeners: [[String]] = []
                func observe(_ argv: [String]) throws -> String {
                    if argv.first == "ss" {
                        listeners.append(argv)
                        return argv.last == "sport = :10001"
                            ? "LISTEN with a real column layout" : ""
                    }
                    return try inv.run(argv)
                }
                await #expect(throws: AppTerminalError.self) {
                    try await candidate.check(home: home, cleanup: false, run: observe)
                }
                #expect(inv.rows == original)
                #expect(!inv.calls.contains { $0.contains("rm") })
                inv.faults = [["docker", "buildx", "rm", app]]
                listeners.removeAll()
                do {
                    try await candidate.check(home: home, cleanup: true, run: observe)
                    Issue.record("Lost HTTP cleanup failures")
                } catch {
                    let text = String(describing: error)
                    #expect(text.contains("remove " + app))
                    #expect(text.contains("HTTP listener remains on port 10001"))
                }
                #expect(inv.rows[inv.tasks] == [foreign] && inv.rows[inv.containers] == [foreign])
                let retained = strict ? peer.union(otherRegistry) : peer
                #expect(inv.rows[inv.agent] == retained && inv.rows[inv.docker] == retained)
                let ports = roles.isEmpty ? [10001] : [10001, 10002]
                #expect(listeners == ports.map { ["ss", "-Hltn", "sport = :" + String($0)] })
            }
            #expect(throws: AppTerminalError.self) {
                try SourceBuildResources(app: "e2e-foreign", scope: .http(.single, port: 10001))
            }
        }

        @Test func pairedCleanupReportsBothOccupiedPortsAndIndependentInventoryFailures()
            async throws
        {
            let home = try temporaryHome()
            defer { try? FileManager.default.removeItem(at: home) }
            let inv = Inventory()
            var sockets = [Int32]()
            var ports = [Int]()
            defer { for fd in sockets { _ = close(fd) } }
            for _ in 0..<2 {
                #if os(Linux)
                    let fd = socket(AF_INET, Int32(SOCK_STREAM.rawValue), 0)
                #else
                    let fd = socket(AF_INET, SOCK_STREAM, 0)
                #endif
                try #require(fd >= 0)
                sockets.append(fd)
                var address = sockaddr_in()
                address.sin_family = sa_family_t(AF_INET)
                var length = socklen_t(MemoryLayout<sockaddr_in>.size)
                try withUnsafeMutablePointer(to: &address) { ptr in
                    try ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                        try #require(bind(fd, $0, length) == 0)
                        try #require(getsockname(fd, $0, &length) == 0)
                    }
                }
                ports.append(Int(UInt16(bigEndian: address.sin_port)))
            }
            let cache = home.appendingPathComponent("cache-" + app)
            try Data().write(to: cache)
            let owned = "local.registry/" + app + ":latest"
            let peer = "local.registry/" + app + "-peer:latest"
            inv.rows[inv.agent] = [owned, peer, "unrelated:latest"]
            let remove = ["ctr", "-n", "default", "images", "rm", owned]
            inv.faults = [remove, inv.docker]
            let resource = try SourceBuildResources(
                app: app,
                scope: .pair(port: ports[0], peerPort: ports[1])
            )
            do {
                try await resource.check(home: home, cleanup: true, run: inv.run)
                Issue.record("Lost cleanup failures")
            } catch {
                let text = String(describing: error)
                for fragment in [
                    "remove cache", "list with docker image", "remove " + owned,
                    "port " + String(ports[0]), "port " + String(ports[1]),
                ] {
                    #expect(text.contains(fragment))
                }
            }
            #expect(inv.calls.last == inv.volumes)
            #expect(inv.rows[inv.agent] == [owned, "unrelated:latest"])
            #expect(inv.calls.filter { $0 == inv.agent }.count == 2)
        }

        @Test func attachedResourceGroupsUseExactPrivateIDsAndRecoverIndependently() async throws {
            let app = "e2e-res-12345678-9abc-4def-8012-3456789abcde"
            let ctr = HTTPAppFixture.managedContainerd
            for multi in [false, true] {
                let resource = try SourceBuildResources(resourceApp: app, multiservice: multi)
                let owned = multi ? app + "-db:latest" : app + ":latest"
                let names: Set<String> = multi ? [app, app + "_api", app + "_db"] : [app]
                let inv = Inventory()
                let node = "buildx_buildkit_" + app + "-oci0"
                let foreign = "other.registry/" + owned
                inv.rows = [
                    inv.tasks: names.union([app + "_peer"]), inv.containers: names.union(["peer"]),
                    inv.nodes: [node, "peer"], inv.volumes: [node + "_state", "peer"],
                    inv.builders: [app + "-oci", "peer"], inv.agent: [owned, foreign],
                    inv.docker: [owned, foreign],
                ]
                func run(_ argv: [String]) throws -> String {
                    if argv.first == "ctr" {
                        try #require(argv.starts(with: ctr))
                        return try inv.run(["ctr", "-n", "default"] + argv.dropFirst(ctr.count))
                    }
                    return try inv.run(argv)
                }
                let before = inv.rows
                let collisions = await resource.reconcileGroups(cleanup: false, run: run)
                #expect(collisions.count == 7 && inv.rows == before)
                #expect(!inv.calls.contains { $0.contains("rm") })
                inv.faults = [inv.builders, ["ctr", "-n", "default", "images", "rm", owned]]
                let errors = await resource.reconcileGroups(cleanup: true, run: run).joined(
                    separator: "\n"
                )
                #expect(
                    errors.contains("list with docker buildx") && errors.contains("remove " + owned)
                )
                #expect(
                    inv.rows[inv.tasks] == [app + "_peer"] && inv.rows[inv.containers] == ["peer"]
                )
                #expect(inv.rows[inv.nodes] == ["peer"] && inv.rows[inv.volumes] == ["peer"])
                #expect(
                    inv.rows[inv.docker] == [foreign] && inv.rows[inv.agent] == [owned, foreign]
                )
                inv.faults = []
                let final = await resource.reconcileGroups(cleanup: true, run: run)
                #expect(
                    final.isEmpty && inv.rows[inv.builders] == ["peer"]
                        && inv.rows[inv.agent] == [foreign]
                )
            }
        }

        @Test func resourceLimitsRequireFourActualBooleans() throws {
            let keys = ["MemoryLimit", "CpuCfsPeriod", "CpuCfsQuota", "PidsLimit"]
            let base: [String: Any] = Dictionary(uniqueKeysWithValues: keys.map { ($0, true) })
            try ManagedResourceCapabilities.requireLimits(
                JSONSerialization.data(withJSONObject: base)
            )
            for key in keys {
                for invalid: Any? in [nil, false, 1, "true"] {
                    var value = base
                    value[key] = invalid
                    let data = try JSONSerialization.data(withJSONObject: value)
                    #expect(throws: (any Error).self) {
                        try ManagedResourceCapabilities.requireLimits(data)
                    }
                }
            }
        }

        @Test func independentlyRemovesAndRelistsEveryMatchingGroup() async throws {
            let home = try temporaryHome()
            defer { try? FileManager.default.removeItem(at: home) }
            let peer = app + "-peer"
            let inv = Inventory()
            let image = app + ":latest"
            let builderRemove = ["docker", "buildx", "rm", app]
            inv.rows = [
                inv.builders: [app, "other"], inv.agent: [image, "foreign:latest"],
                inv.docker: ["mirror/" + peer + ":latest", app + ":previous"],
            ]
            inv.faults = [builderRemove, inv.agent]
            inv.retained = ["mirror/" + peer + ":latest"]
            let resource = try SourceBuildResources(
                app: app,
                scope: .pair(port: 41001, peerPort: 41002)
            )
            do {
                try await resource.check(home: home, cleanup: true, run: inv.run)
                Issue.record("Lost independent failures")
            } catch {
                let text = String(describing: error)
                for fragment in [
                    "remove " + app, "list with ctr", "unexpected resources", "mirror/" + peer,
                ] {
                    #expect(text.contains(fragment))
                }
            }
            #expect(inv.calls.filter { $0 == inv.builders }.count == 2)
            #expect(inv.calls.filter { $0 == inv.docker }.count == 2)
            #expect(inv.calls.contains(["docker", "image", "rm", "mirror/" + peer + ":latest"]))
            #expect(inv.calls.contains(inv.volumes))

            inv.faults = [inv.builders]
            inv.retained = []
            await #expect(throws: AppTerminalError.self) {
                try await resource.check(home: home, cleanup: true, run: inv.run)
            }
            #expect(inv.rows[inv.docker] == [app + ":previous"])
            #expect(inv.rows[inv.agent] == ["foreign:latest"])
        }

        @Test func singleAndStagefilePreserveUnrelatedObjectsAndRejectCacheLink() async throws {
            let home = try temporaryHome()
            defer { try? FileManager.default.removeItem(at: home) }
            let inv = Inventory()
            let tag = "some.registry/" + app + ":latest"
            let peer = app + "-peer:latest"
            inv.rows[inv.agent] = [tag, peer]
            let single = try SourceBuildResources(app: app, scope: .single)
            let cache = home.appendingPathComponent("cache-" + app)
            let target = home.appendingPathComponent("other")
            try FileManager.default.createDirectory(at: target, withIntermediateDirectories: false)
            try FileManager.default.createSymbolicLink(at: cache, withDestinationURL: target)
            await #expect(throws: AppTerminalError.self) {
                try await single.check(home: home, cleanup: false, run: inv.run)
            }
            #expect(!inv.calls.contains { $0.contains("rm") })
            await #expect(throws: AppTerminalError.self) {
                try await single.check(home: home, cleanup: true, run: inv.run)
            }
            #expect(inv.rows[inv.agent] == [peer])
            #expect(
                try FileManager.default.destinationOfSymbolicLink(atPath: cache.path) == target.path
            )
            #expect(FileManager.default.fileExists(atPath: target.path))

            let stage = "e2e-stage-example"
            let stageResource = try SourceBuildResources(app: stage, scope: .stagefile)
            let stageCache = home.appendingPathComponent("cache-" + stage)
            try FileManager.default.createDirectory(
                at: stageCache,
                withIntermediateDirectories: false
            )
            let node = "buildx_buildkit_" + stage + "0"
            inv.rows[inv.nodes] = [stage + "-check-api", node, "other"]
            inv.rows[inv.docker] = [stage + "-extra:latest", stage + "-extra:previous"]
            inv.rows[inv.volumes] = [node + "_state", "unrelated"]
            inv.faults = [inv.builders]
            await #expect(throws: AppTerminalError.self) {
                try await stageResource.check(home: home, cleanup: true, run: inv.run)
            }
            #expect(inv.rows[inv.nodes] == ["other"])
            #expect(inv.rows[inv.volumes] == ["unrelated"])
            #expect(inv.rows[inv.docker] == [stage + "-extra:previous"])
            #expect(!FileManager.default.fileExists(atPath: stageCache.path))
        }

        @Test func nativeAndServiceNamesAreExactAndPortsRemainIndependent() async throws {
            let home = try temporaryHome()
            defer { try? FileManager.default.removeItem(at: home) }
            #if os(Linux)
                let fd = socket(AF_INET, Int32(SOCK_STREAM.rawValue), 0)
            #else
                let fd = socket(AF_INET, SOCK_STREAM, 0)
            #endif
            try #require(fd >= 0)
            defer { _ = close(fd) }
            var addr = sockaddr_in()
            addr.sin_family = sa_family_t(AF_INET)
            var size = socklen_t(MemoryLayout<sockaddr_in>.size)
            try withUnsafeMutablePointer(to: &addr) { p in
                try p.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                    try #require(bind(fd, $0, size) == 0)
                    try #require(getsockname(fd, $0, &size) == 0)
                }
            }
            let busy = Int(UInt16(bigEndian: addr.sin_port))
            let inv = Inventory()
            inv.rows[inv.agent] = [
                "example.com/" + app + ":latest", "docker.io/library/" + app + ":latest",
            ]
            let native = try SourceBuildResources(
                app: app,
                scope: .nativeLayers(port: 8000, peerPort: busy)
            )
            do {
                try await native.check(home: home, cleanup: true, run: inv.run)
                Issue.record("Accepted a busy peer port")
            } catch { #expect(String(describing: error).contains("port \(busy):")) }
            #expect(inv.rows[inv.agent] == ["example.com/" + app + ":latest"])
            let service = try SourceBuildResources(
                app: app,
                scope: .serviceRecovery(port: 8000, peerPort: busy)
            )
            inv.rows[inv.tasks] = [app + "_api", app + "_foreign"]
            inv.rows[inv.containers] = [app + "_worker", app + "_foreign"]
            inv.rows[inv.agent] = [
                "localhost:5000/" + app + "-backend:latest", "other/" + app + "-backend:latest",
            ]
            await #expect(throws: AppTerminalError.self) {
                try await service.check(home: home, cleanup: true, run: inv.run)
            }
            #expect(inv.rows[inv.tasks] == [app + "_foreign"])
            #expect(inv.rows[inv.containers] == [app + "_foreign"])
            #expect(inv.rows[inv.agent] == ["other/" + app + "-backend:latest"])
            #expect(throws: AppTerminalError.self) {
                try SourceBuildResources(
                    app: "e2e-src-other",
                    scope: .serviceRecovery(port: 8000, peerPort: busy)
                )
            }
            #expect(throws: AppTerminalError.self) {
                try SourceBuildResources(
                    app: app,
                    scope: .serviceRecovery(port: 65535, peerPort: 10000)
                )
            }
            #expect(throws: AppTerminalError.self) {
                try SourceBuildResources(
                    app: app,
                    scope: .serviceRecovery(port: 8000, peerPort: 8002)
                )
            }
            #expect(throws: AppTerminalError.self) {
                try SourceBuildResources(app: "e2e-src-../outside", scope: .single)
            }
        }
    }
#endif
