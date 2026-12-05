import Foundation
import WendyE2ETesting
import WendyE2EWorkspace

#if os(Linux)
    import Glibc
    import CoreFoundation
    #if canImport(CDispatch)
        import CDispatch
    #endif
#endif

struct ROS2HostRuntime {
    let inspection: ROS2ServiceInspection
    let work: URL
    let repo: URL
    var app: String { inspection.app }
    static let sidecar = "wendy-ros2-cli-sidecar-cyclonedds"
    static let docker = ["docker", "--host", "unix:///run/docker.sock"]

    static func checkInitial(_ before: ROS2ResourceInventory, app: String, deviceBus: Bool) throws {
        let rows = [before.tasks, before.containers, before.images, before.builders,
                    before.dockerContainers, before.dockerImages, before.volumes]
        guard !rows.joined().contains(where: { $0.contains(app) }),
            before.dockerImages.contains(where: { $0.hasPrefix("moby/buildkit:buildx-stable-1 ") }),
            !deviceBus || before.tasks.isEmpty && before.containers.isEmpty && before.images.isEmpty
        else { throw ROS2ServiceProcesses.Invalid("ROS fixture collision, cold build cache or occupied device bus") }
    }

    static func checkVacantContainer(_ name: String, labels: [String: String]) throws {
        guard !name.hasPrefix("wendy-ros2-"), !labels.keys.contains(where: { $0.contains("ros2") }) else {
            throw ROS2ServiceProcesses.Invalid("ROS runtime already in use: " + name)
        }
    }

    static func checkLoopback(_ bytes: Data) throws {
        guard FixtureJSONSyntax.problem(in: bytes) == nil else {
            throw ROS2ServiceProcesses.Invalid("Malformed link inventory JSON")
        }
        let rows = try JSONSerialization.jsonObject(with: bytes) as? [[String: Any]]
        guard let rows, rows.count == 1, let row = rows.first,
            row["ifname"] as? String == "lo", let flags = row["flags"] as? [String],
            Set(flags).isSuperset(of: ["LOOPBACK", "UP"])
        else { throw ROS2ServiceProcesses.Invalid("Device bus requires only active loopback") }
    }

    static func checkLock(stage: Data, lock: String) throws {
        let rows = lock.components(separatedBy: .newlines)
        guard rows.contains("sourceHash: " + (try NativeTutorialImage.digest(stage))),
            rows.map({ $0.trimmingCharacters(in: .whitespaces) }).contains("ros:humble: " + ROS2HumbleImage.base)
        else { throw ROS2ServiceProcesses.Invalid("Unexpected ROS example source lock") }
    }

    #if os(Linux)
        func prepare(runDirectory: String) async throws {
            var machine = utsname()
            guard uname(&machine) == 0 else { throw POSIXError(.EIO) }
            let arch = withUnsafeBytes(of: machine.machine) {
                String(decoding: $0.prefix { $0 != 0 }, as: UTF8.self)
            }
            guard arch == "aarch64" else { throw ROS2ServiceProcesses.Invalid("ROS fixture requires ARM64") }
            if inspection.deviceBus { try await requireDeviceBus(runDirectory) }
            let dockerPID = try HTTPDockerSocket.requireLocalPeer(inspection.cli)
            guard try MediaEpisodeFixture.text("/proc/\(dockerPID)/comm") == "dockerd" else {
                throw ROS2ServiceProcesses.Invalid("Unexpected Docker socket peer")
            }
            let root = try await inspection.command(Self.docker + ["info", "--format", "{{.DockerRootDir}}"])
            for path in [work.path, root] {
                var fs = statvfs()
                guard statvfs(path, &fs) == 0 else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
                let free = UInt64(fs.f_bavail) * UInt64(fs.f_frsize)
                guard free >= 12 * 1024 * 1024 * 1024 else {
                    throw ROS2ServiceProcesses.Invalid("Insufficient private build space at " + path)
                }
                print("\(path): \(free) free bytes")
            }
            let before = try await inspection.inventory()
            try Self.checkInitial(before, app: app, deviceBus: inspection.deviceBus)
            for name in before.containers {
                let info = try await inspection.document(["containers", "info", name])
                let labels = try Self.labels(info)
                try Self.checkVacantContainer(name, labels: labels)
            }
            guard !FileManager.default.fileExists(atPath: "/run/wendy/shm/" + app) else {
                throw ROS2ServiceProcesses.Invalid("Shared memory path already exists")
            }
            let project = work.appendingPathComponent(app)
            let example = repo.appendingPathComponent("Examples/ROS2")
            let fm = FileManager.default
            if inspection.deviceBus {
                try fm.createDirectory(at: project, withIntermediateDirectories: false)
                for role in ["talker", "listener"] {
                    try fm.copyItem(at: example.appendingPathComponent(role), to: project.appendingPathComponent(role))
                }
                let config: [String: Any] = [
                    "appId": app, "platform": "linux", "version": "1.0.0",
                    "entitlements": [["type": "network", "mode": "host"]],
                    "frameworks": ["ros2": ["scope": "device", "domainId": 42, "rmw": "rmw_cyclonedds_cpp", "distro": "humble"]],
                    "services": ["talker": ["context": "./talker"], "listener": ["context": "./listener", "dependsOn": ["talker"]]],
                ]
                try JSONSerialization.data(withJSONObject: config).write(to: project.appendingPathComponent("wendy.json"))
            } else {
                try fm.copyItem(at: example, to: project)
                let manifest = project.appendingPathComponent("wendy.json")
                var config = try WendyFixtureJSON.object(Data(contentsOf: manifest))
                config["appId"] = app
                try JSONSerialization.data(withJSONObject: config).write(to: manifest)
            }
            for role in ["talker", "listener"] {
                let stage = project.appendingPathComponent(role + "/build.stagefile.yaml")
                try Self.checkLock(stage: Data(contentsOf: stage), lock: String(contentsOf: stage.deletingLastPathComponent().appendingPathComponent("build.stagefile.lock.yaml"), encoding: .utf8))
            }
            try JSONEncoder().encode(before).write(to: project.appendingPathComponent("inventory.json"), options: .withoutOverwriting)
        }

        private func requireDeviceBus(_ run: String) async throws {
            let network = "/proc/self/ns/net"
            let agent = try Int32(MediaEpisodeFixture.text(run + "/managed-agent/pid"))
            guard let agent, agent > 1,
                try !MediaEpisodeFixture.sameFile(network, "/proc/1/ns/net"),
                try MediaEpisodeFixture.sameFile("/proc/self/ns/pid", "/proc/1/ns/pid"),
                try MediaEpisodeFixture.sameFile(network, "/proc/\(agent)/ns/net")
            else { throw ROS2ServiceProcesses.Invalid("Unexpected private Agent network or PID namespace") }
            let peer = try containerdPeer()
            guard peer > 1, try MediaEpisodeFixture.text("/proc/\(peer)/comm") == "containerd",
                try MediaEpisodeFixture.sameFile(network, "/proc/\(peer)/ns/net")
            else { throw ROS2ServiceProcesses.Invalid("Unexpected containerd network") }
            let links = try await inspection.command(["ip", "-json", "link", "show"])
            try Self.checkLoopback(Data(links.utf8))
        }

        private func containerdPeer() throws -> Int32 {
            let fd = socket(AF_UNIX, Int32(SOCK_STREAM.rawValue | SOCK_CLOEXEC.rawValue), 0)
            guard fd >= 0 else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
            defer { _ = close(fd) }
            var address = sockaddr_un()
            address.sun_family = sa_family_t(AF_UNIX)
            withUnsafeMutableBytes(of: &address.sun_path) { $0.copyBytes(from: "/run/containerd/containerd.sock".utf8) }
            let connected = withUnsafePointer(to: &address) {
                $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { connect(fd, $0, socklen_t(MemoryLayout<sockaddr_un>.size)) }
            }
            guard connected == 0 else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
            var credentials = [Int32](repeating: 0, count: 3)
            var length = socklen_t(12)
            let status = credentials.withUnsafeMutableBytes { getsockopt(fd, SOL_SOCKET, SO_PEERCRED, $0.baseAddress, &length) }
            guard status == 0, length == 12, credentials[1] == 0 else {
                throw ROS2ServiceProcesses.Invalid("Unexpected containerd socket credentials")
            }
            return credentials[0]
        }
    #endif

    static func labels(_ info: [String: Any]) throws -> [String: String] {
        guard let labels = info["Labels"] as? [String: String] else {
            // Containerd uses null for an unlabelled unrelated container.
            if info["Labels"] is NSNull { return [:] }
            throw ROS2ServiceProcesses.Invalid("Malformed container labels")
        }
        return labels
    }
}
