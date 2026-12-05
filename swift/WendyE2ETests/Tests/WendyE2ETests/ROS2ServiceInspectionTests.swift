import Foundation
import Testing

@Suite struct ROS2ServiceInspectionTests {
    @Test func requiresScopedServiceOwnershipAndNetworkEntitlement() throws {
        let app = "fixture"
        let image = "localhost:5000/fixture-listener:latest"
        var labels = ["sh.wendy/app.id": app, "sh.wendy/service": "listener", "sh.wendy/entitlement.ros2": ""]
        func info(_ namespaces: [String]) -> [String: Any] {
            ["Image": image, "Labels": labels, "Spec": ["linux": ["namespaces": namespaces.map { ["type": $0] }]]]
        }
        labels["sh.wendy/entitlement.network"] = "mode=host"
        #expect(try ROS2ServiceInspection.checkOwner(info(["ipc"]), app: app, role: "listener", deviceBus: true) == image)
        #expect(throws: (any Error).self) {
            try ROS2ServiceInspection.checkOwner(info(["network", "ipc"]), app: app, role: "listener", deviceBus: true)
        }
        #expect(throws: (any Error).self) {
            try ROS2ServiceInspection.checkOwner(info([]), app: app, role: "listener", deviceBus: true)
        }
        labels["sh.wendy/isolation"] = "shared-ipc"
        #expect(try ROS2ServiceInspection.checkOwner(info(["ipc"]), app: app, role: "listener", deviceBus: false) == image)
        #expect(throws: (any Error).self) {
            try ROS2ServiceInspection.checkOwner(info(["ipc"]), app: app, role: "listener", deviceBus: true)
        }
        labels["sh.wendy/app.id"] = "foreign"
        #expect(throws: (any Error).self) {
            try ROS2ServiceInspection.checkOwner(info(["ipc"]), app: app, role: "listener", deviceBus: false)
        }
    }

    @Test func checksActualDDSEnvironmentAndPreservesCycloneConfiguration() throws {
        let rows = ["ROS_DOMAIN_ID=42", "ROS_LOCALHOST_ONLY=1", "RMW_IMPLEMENTATION=rmw_cyclonedds_cpp", "CYCLONEDDS_URI=key=value"]
        func bytes(_ rows: [String]) -> Data { Data((rows.joined(separator: "\0") + "\0").utf8) }
        #expect(try ROS2ServiceInspection.ddsEnvironment(bytes(rows))["CYCLONEDDS_URI"] == "key=value")
        #expect(throws: (any Error).self) { try ROS2ServiceInspection.ddsEnvironment(bytes(Array(rows.dropFirst()))) }
        #expect(throws: (any Error).self) { try ROS2ServiceInspection.ddsEnvironment(bytes(rows + ["ROS_DOMAIN_ID=7"])) }
        #expect(throws: (any Error).self) { try ROS2ServiceInspection.ddsEnvironment(bytes(rows + ["broken"])) }
        #expect(throws: (any Error).self) { try ROS2ServiceInspection.ddsEnvironment(Data([0xff])) }
    }
}
