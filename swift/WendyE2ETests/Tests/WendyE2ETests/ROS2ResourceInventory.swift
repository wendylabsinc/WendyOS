import Foundation

/// Containerd and Docker resources observed by the private ROS fixture.
struct ROS2ResourceInventory: Codable, Equatable {
    let tasks, containers, images, builders, dockerContainers, dockerImages, volumes: [String]
}

extension ROS2ServiceInspection {
    #if os(Linux)
        func inventory() async throws -> ROS2ResourceInventory {
            let docker = ["docker", "--host", "unix:///run/docker.sock"]
            func lines(_ argv: [String]) async throws -> [String] {
                let text = try await command(argv)
                return text.isEmpty ? [] : text.components(separatedBy: "\n")
            }
            let tasks = try await lines(Self.ctr + ["tasks", "ls"]).dropFirst().sorted()
            let containers = try await lines(Self.ctr + ["containers", "ls", "-q"]).sorted()
            let imageRows = try await lines(Self.ctr + ["images", "ls"]).dropFirst()
            let images = imageRows.map { line in
                let fields = line.split(whereSeparator: \.isWhitespace)
                return [fields.first, fields.dropFirst(2).first].compactMap { $0 }.joined(separator: " ")
            }.sorted()
            return try await ROS2ResourceInventory(
                tasks: tasks, containers: containers, images: images,
                builders: lines(docker + ["buildx", "ls", "--format", "{{.Name}}"]).sorted(),
                dockerContainers: lines(docker + ["ps", "-a", "--format", "{{.Names}} {{.ID}}"]).sorted(),
                dockerImages: lines(docker + ["image", "ls", "--format", "{{.Repository}}:{{.Tag}} {{.ID}}"]).sorted(),
                volumes: lines(docker + ["volume", "ls", "-q"]).sorted()
            )
        }
    #endif
}
