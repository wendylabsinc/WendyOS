import Foundation
import WendyE2ETesting

struct ROS2ServiceInspection {
    let cli: WendyE2ESession
    let app: String
    let deviceBus: Bool

    static let ctr = ["ctr", "--address", "/run/containerd/containerd.sock", "-n", "default"]

    struct Service {
        let image: String
        let pid: Int32
        let environment: [String: String]
    }

    static func checkOwner(_ info: [String: Any], app: String, role: String, deviceBus: Bool) throws -> String {
        let name = app + "_" + role
        let image = "localhost:5000/" + app + "-" + role + ":latest"
        guard let labels = info["Labels"] as? [String: String],
            labels["sh.wendy/app.id"] == app, labels["sh.wendy/service"] == role,
            labels["sh.wendy/entitlement.ros2"] != nil, info["Image"] as? String == image
        else { throw ROS2ServiceProcesses.Invalid("Incorrect ROS identity or image for " + name) }
        if deviceBus {
            guard labels["sh.wendy/entitlement.network"] == "mode=host",
                (labels["sh.wendy/isolation"] ?? "").isEmpty,
                let spec = info["Spec"] as? [String: Any], let linux = spec["linux"] as? [String: Any],
                let namespaces = linux["namespaces"] as? [[String: Any]],
                namespaces.allSatisfy({ $0["type"] is String && $0["type"] as? String != "network" }),
                namespaces.contains(where: { $0["type"] as? String == "ipc" })
            else { throw ROS2ServiceProcesses.Invalid("Incorrect device-bus specification for " + name) }
        } else if labels["sh.wendy/isolation"] != "shared-ipc" {
            throw ROS2ServiceProcesses.Invalid("Incorrect shared isolation for " + name)
        }
        return image
    }

    static func ddsEnvironment(_ bytes: Data) throws -> [String: String] {
        guard let env = String(data: bytes, encoding: .utf8) else {
            throw ROS2ServiceProcesses.Invalid("Invalid service environment encoding")
        }
        var variables: [String: String] = [:]
        for entry in env.split(separator: "\0") {
            guard let separator = entry.firstIndex(of: "=") else {
                throw ROS2ServiceProcesses.Invalid("Invalid service environment")
            }
            variables[String(entry[..<separator])] = String(entry[entry.index(after: separator)...])
        }
        guard variables["ROS_DOMAIN_ID"] == "42", variables["ROS_LOCALHOST_ONLY"] == "1",
            variables["RMW_IMPLEMENTATION"] == "rmw_cyclonedds_cpp"
        else { throw ROS2ServiceProcesses.Invalid("Incorrect service DDS environment") }
        return variables
    }

    #if os(Linux)
        func command(_ arguments: [String], recording: WendyProcessRecording = .publicCommand) async throws -> String {
            let result = try await cli.run(
                executable: "/usr/bin/env", arguments: arguments,
                timeoutSeconds: 90, requireUTF8: true, recording: recording
            )
            try result.requireSuccess()
            return result.stdout.trimmingCharacters(in: .whitespacesAndNewlines)
        }

        private func document(_ arguments: [String]) async throws -> [String: Any] {
            let text = try await command(Self.ctr + arguments, recording: .privateCommand)
            return try WendyFixtureJSON.object(Data(text.utf8))
        }

        func service(_ role: String) async throws -> Service {
            let name = app + "_" + role
            let info = try await document(["containers", "info", name])
            let image = try Self.checkOwner(info, app: app, role: role, deviceBus: deviceBus)
            let table = try await command(Self.ctr + ["tasks", "ls"])
            let pid = try ROS2ServiceProcesses.runningPID(name, in: table)
            let bytes = try Data(contentsOf: URL(fileURLWithPath: "/proc/\(pid)/environ"))
            return try Service(image: image, pid: pid, environment: Self.ddsEnvironment(bytes))
        }

        func imageDigest(_ image: String) async throws -> String {
            let listing = try await command(Self.ctr + ["images", "ls"])
            let digest = try ROS2HumbleImage.imageDigest(listing, image: image)
            var manifest = try await document(["content", "get", digest])
            if let child = try ROS2HumbleImage.arm64Child(manifest) {
                manifest = try await document(["content", "get", child])
            }
            guard let config = manifest["config"] as? [String: Any], let hash = config["digest"] as? String else {
                throw ROS2ServiceProcesses.Invalid("Missing image configuration")
            }
            try NativeTutorialImage.requireDigest(hash)
            try ROS2HumbleImage.verifyBase(await document(["content", "get", hash]))
            print(image, digest, hash, ROS2HumbleImage.baseFingerprint.dropFirst("sha256:".count))
            return digest
        }

        func checkGraphServices() async throws -> [String: Int] {
            let publisher = try await service("talker")
            let subscriber = try await service("listener")
            for service in [publisher, subscriber] {
                _ = try await imageDigest(service.image)
                _ = try await command([
                    "dpkg-query", "--admindir=/proc/\(service.pid)/root/var/lib/dpkg", "-W",
                    "ros-humble-demo-nodes-cpp", "ros-humble-rmw-cyclonedds-cpp",
                ])
            }
            let resources = try await inventory()
            print(resources.images.joined(separator: "\n"))
            return ["talker": Int(publisher.pid), "listener": Int(subscriber.pid)]
        }
    #endif
}
