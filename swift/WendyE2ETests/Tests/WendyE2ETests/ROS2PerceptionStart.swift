import Foundation
import WendyE2ETesting

extension ROS2CameraObserver {
    func startPeer() async throws {
        #if os(Linux)
            let app = directory.deletingLastPathComponent().lastPathComponent
            let inspection = ROS2ServiceInspection(cli: cli, app: app, deviceBus: true)
            let publisher = try await inspection.service("talker")
            let pid = publisher.pid
            guard try MediaEpisodeFixture.sameFile("/proc/self/ns/net", "/proc/\(pid)/ns/net") else { throw ROS2ServiceProcesses.Invalid("Foreign publisher network") }
            let original = try MediaEpisodeFixture.identity(pid)
            let digest = try await inspection.imageDigest(publisher.image)
            let installed = try await inspection.command([
                "dpkg-query", "--admindir=/proc/\(pid)/root/var/lib/dpkg", "-W",
                #"-f=${binary:Package} ${Version} ${Architecture} ${Status}\n"#,
            ] + ROS2HumbleImage.packages)
            try ROS2HumbleImage.verifyPackages(installed)
            let receipt = ["image": publisher.image, "digest": digest, "base": ROS2HumbleImage.base, "packages": installed]
            try JSONEncoder().encode(receipt).write(
                to: directory.appendingPathComponent("source-image.json"), options: .withoutOverwriting
            )
            guard try MediaEpisodeFixture.identity(pid) == original else {
                throw ROS2ServiceProcesses.Invalid("Publisher changed during image inspection")
            }
            let environment = ["ROS_DOMAIN_ID", "ROS_LOCALHOST_ONLY", "RMW_IMPLEMENTATION", "CYCLONEDDS_URI"]
                .compactMap { key in publisher.environment[key].map { key + "=" + $0 } }
            _ = try await inspection.command(Self.containerd + [
                "run", "-d", "--null-io", "--label", "e2e.observer=" + app,
                "--with-ns", "network:/proc/\(pid)/ns/net", "--with-ns", "ipc:/proc/\(pid)/ns/ipc",
                "--mount", "type=bind,src=\(directory.path)/download,dst=/download,options=rbind:ro",
                publisher.image, app + "-observer", "/usr/bin/env",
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

}
