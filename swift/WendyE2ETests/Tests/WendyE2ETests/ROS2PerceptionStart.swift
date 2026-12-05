import Foundation
import WendyE2ETesting

extension ROS2CameraObserver {
    func startPeer() async throws {
        #if os(Linux)
            let app = directory.deletingLastPathComponent().lastPathComponent
            let service = app + "_talker"
            let image = "localhost:5000/" + app + "-talker:latest"
            let info = try await peerContainerJSON(["containers", "info", service])
            guard let labels = info["Labels"] as? [String: String],
                labels["sh.wendy/app.id"] == app, labels["sh.wendy/service"] == "talker",
                labels["sh.wendy/entitlement.network"] == "mode=host",
                (labels["sh.wendy/isolation"] ?? "").isEmpty,
                labels["sh.wendy/entitlement.ros2"] != nil, info["Image"] as? String == image,
                let spec = info["Spec"] as? [String: Any], let linux = spec["linux"] as? [String: Any],
                let namespaces = linux["namespaces"] as? [[String: Any]],
                namespaces.allSatisfy({ $0["type"] is String && $0["type"] as? String != "network" }),
                namespaces.contains(where: { $0["type"] as? String == "ipc" })
            else { throw ROS2ServiceProcesses.Invalid("Incorrect device-bus publisher " + service) }
            let table = try await peerCommand(Self.containerd + ["tasks", "ls"])
            let sourcePID = try Self.runningPID(service, in: table)
            let pid = Int(sourcePID)
            guard try MediaEpisodeFixture.sameFile("/proc/self/ns/net", "/proc/\(pid)/ns/net") else { throw ROS2ServiceProcesses.Invalid("Foreign publisher network") }
            let original = try MediaEpisodeFixture.identity(sourcePID)
            let envBytes = try Data(contentsOf: URL(fileURLWithPath: "/proc/\(pid)/environ"))
            guard let env = String(data: envBytes, encoding: .utf8) else {
                throw ROS2ServiceProcesses.Invalid("Invalid publisher environment encoding")
            }
            var variables: [String: String] = [:]
            for entry in env.split(separator: "\0") {
                guard let separator = entry.firstIndex(of: "=") else {
                    throw ROS2ServiceProcesses.Invalid("Invalid publisher environment")
                }
                variables[String(entry[..<separator])] = String(entry[entry.index(after: separator)...])
            }
            guard variables["ROS_DOMAIN_ID"] == "42", variables["ROS_LOCALHOST_ONLY"] == "1",
                variables["RMW_IMPLEMENTATION"] == "rmw_cyclonedds_cpp"
            else { throw ROS2ServiceProcesses.Invalid("Incorrect publisher DDS environment") }
            try await recordPublisherImage(image, pid: pid)
            guard try MediaEpisodeFixture.identity(sourcePID) == original else {
                throw ROS2ServiceProcesses.Invalid("Publisher changed during image inspection")
            }
            let environment = ["ROS_DOMAIN_ID", "ROS_LOCALHOST_ONLY", "RMW_IMPLEMENTATION", "CYCLONEDDS_URI"]
                .compactMap { key in variables[key].map { key + "=" + $0 } }
            _ = try await peerCommand(Self.containerd + [
                "run", "-d", "--null-io", "--label", "e2e.observer=" + app,
                "--with-ns", "network:/proc/\(pid)/ns/net", "--with-ns", "ipc:/proc/\(pid)/ns/ipc",
                "--mount", "type=bind,src=\(directory.path)/download,dst=/download,options=rbind:ro",
                image, app + "-observer", "/usr/bin/env",
            ] + environment + ["/bin/bash", "-c", "source /opt/ros/humble/setup.bash && exec python3 /perception/peer.py"])
            let identity = try await currentPeerIdentity()
            let fields: [Any] = [identity.pid, String(identity.birth)]
            try JSONSerialization.data(withJSONObject: fields).write(
                to: directory.appendingPathComponent("peer-id.json"), options: .withoutOverwriting
            )
        #else
            throw CocoaError(.featureUnsupported)
        #endif
    }

    #if os(Linux)
        private func peerCommand(_ arguments: [String]) async throws -> String {
            let result = try await cli.run(
                executable: "/usr/bin/env", arguments: arguments,
                timeoutSeconds: 90, requireUTF8: true
            )
            try result.requireSuccess()
            return result.stdout.trimmingCharacters(in: .whitespacesAndNewlines)
        }

        private func peerContainerJSON(_ arguments: [String]) async throws -> [String: Any] {
            let result = try await cli.run(
                executable: "/usr/bin/env", arguments: Self.containerd + arguments,
                timeoutSeconds: 90, requireUTF8: true, recording: .privateCommand
            )
            try result.requireSuccess()
            return try WendyFixtureJSON.object(Data(result.stdout.utf8))
        }

        private func recordPublisherImage(_ image: String, pid: Int) async throws {
            let listing = try await peerCommand(Self.containerd + ["images", "ls"])
            let digest = try ROS2HumbleImage.imageDigest(listing, image: image)
            var manifest = try await peerContainerJSON(["content", "get", digest])
            if let child = try ROS2HumbleImage.arm64Child(manifest) {
                manifest = try await peerContainerJSON(["content", "get", child])
            }
            guard let config = manifest["config"] as? [String: Any], let hash = config["digest"] as? String else {
                throw ROS2ServiceProcesses.Invalid("Missing image configuration")
            }
            try NativeTutorialImage.requireDigest(hash)
            try ROS2HumbleImage.verifyBase(await peerContainerJSON(["content", "get", hash]))
            print(image, digest, hash, ROS2HumbleImage.baseFingerprint.dropFirst("sha256:".count))
            let installed = try await peerCommand([
                "dpkg-query", "--admindir=/proc/\(pid)/root/var/lib/dpkg", "-W",
                #"-f=${binary:Package} ${Version} ${Architecture} ${Status}\n"#,
            ] + ROS2HumbleImage.packages)
            try ROS2HumbleImage.verifyPackages(installed)
            let receipt = ["image": image, "digest": digest, "base": ROS2HumbleImage.base, "packages": installed]
            try JSONEncoder().encode(receipt).write(
                to: directory.appendingPathComponent("source-image.json"), options: .withoutOverwriting
            )
        }
    #endif
}
