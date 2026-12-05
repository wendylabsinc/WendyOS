import Foundation
import Testing

@Suite struct ROS2HostRuntimeTests {
    private func inventory(_ tasks: [String] = [], containers: [String] = [], images: [String] = [], builders: [String] = []) -> ROS2ResourceInventory {
        ROS2ResourceInventory(tasks: tasks, containers: containers, images: images, builders: builders,
                             dockerContainers: [], dockerImages: ["moby/buildkit:buildx-stable-1 abc"], volumes: [])
    }

    @Test func `preparation refuses collisions and existing ROS activity`() throws {
        try ROS2HostRuntime.checkInitial(inventory(), app: "owned", deviceBus: true)
        #expect(throws: (any Error).self) { try ROS2HostRuntime.checkInitial(inventory(builders: ["owned-mtls"]), app: "owned", deviceBus: false) }
        #expect(throws: (any Error).self) { try ROS2HostRuntime.checkInitial(inventory(containers: ["other"]), app: "owned", deviceBus: true) }
        try ROS2HostRuntime.checkVacantContainer("other", labels: ["independent": "yes"])
        #expect(throws: (any Error).self) { try ROS2HostRuntime.checkVacantContainer("wendy-ros2-foreign", labels: [:]) }
        #expect(throws: (any Error).self) { try ROS2HostRuntime.checkVacantContainer("other", labels: ["sh.wendy/ros2.rmw": "x"]) }
        #expect(throws: (any Error).self) { try ROS2HostRuntime.labels(["Labels": ["bad": 5]]) }
        #expect(try ROS2HostRuntime.labels(["Labels": NSNull()]).isEmpty)
    }

    @Test func `device bus requires the sole active loopback`() throws {
        let good: [[String: Any]] = [["ifname": "lo", "flags": ["UP", "LOOPBACK", "LOWER_UP"]]]
        try ROS2HostRuntime.checkLoopback(JSONSerialization.data(withJSONObject: good))
        for rows in [[], [["ifname": "lo", "flags": ["LOOPBACK"]]], good + [["ifname": "eth0"]]] {
            #expect(throws: (any Error).self) { try ROS2HostRuntime.checkLoopback(JSONSerialization.data(withJSONObject: rows)) }
        }
        for text in ["null", #"[{"ifname":"lo","flags":["LOOPBACK","UP"]},]"#] {
            #expect(throws: (any Error).self) { try ROS2HostRuntime.checkLoopback(Data(text.utf8)) }
        }
    }

    @Test func `source lock checks exact stage and Humble base`() throws {
        let data = Data("actual stage\n".utf8)
        let lock = "sourceHash: " + (try NativeTutorialImage.digest(data)) + "\n  ros:humble: " + ROS2HumbleImage.base + "\n"
        try ROS2HostRuntime.checkLock(stage: data, lock: lock)
        #expect(throws: (any Error).self) { try ROS2HostRuntime.checkLock(stage: Data("other".utf8), lock: lock) }
        #expect(throws: (any Error).self) { try ROS2HostRuntime.checkLock(stage: data, lock: lock.replacingOccurrences(of: ROS2HumbleImage.base, with: "sha256:wrong")) }
    }

    @Test func `observer and cleanup ownership require the original app`() throws {
        let app = "owned"
        try ROS2HostRuntime.checkSidecar(["sh.wendy/ros2.anchor.id": "owned_listener", "sh.wendy/ros2.rmw": "rmw_cyclonedds_cpp"], app: app)
        #expect(throws: (any Error).self) { try ROS2HostRuntime.checkSidecar(["sh.wendy/ros2.anchor.id": "foreign_talker", "sh.wendy/ros2.rmw": "rmw_cyclonedds_cpp"], app: app) }
        let cases: [(String, [String: String])] = [
            ("owned-observer", ["e2e.observer": app]),
            (ROS2HostRuntime.sidecar, ["sh.wendy/ros2.anchor.id": "owned_talker", "sh.wendy/ros2.sidecar": "humble"]),
            ("owned_listener", ["sh.wendy/app.id": app, "sh.wendy/service": "listener"]),
        ]
        for (name, labels) in cases {
            try ROS2ResourceCleanup.checkOwner(labels, name: name, app: app)
            #expect(throws: (any Error).self) { try ROS2ResourceCleanup.checkOwner(labels.mapValues { _ in "foreign" }, name: name, app: app) }
        }
    }

    @Test func `task table rejects malformed and duplicate rows`() throws {
        #expect(try ROS2TaskTable.decode("TASK PID STATUS\nowned 42 RUNNING")["owned"] == .init(pid: 42, state: "RUNNING"))
        for text in ["wrong", "TASK PID STATUS\nowned x RUNNING", "TASK PID STATUS\nowned 42 RUNNING extra", "TASK PID STATUS\nowned 42 RUNNING\nowned 43 RUNNING"] {
            #expect(throws: (any Error).self) { try ROS2TaskTable.decode(text) }
        }
        #expect(try ROS2TaskTable.decode("TASK PID STATUS").isEmpty)
    }

    @Test func `final inventory and shared memory refuse incomplete cleanup`() throws {
        let before = inventory()
        try ROS2ResourceCleanup.checkRestored(before: before, final: before, failures: [])
        #expect(throws: (any Error).self) { try ROS2ResourceCleanup.checkRestored(before: before, final: before, failures: ["command failed"]) }
        #expect(throws: (any Error).self) { try ROS2ResourceCleanup.checkRestored(before: before, final: inventory(containers: ["foreign"]), failures: []) }
        try ROS2ResourceCleanup.checkSharedMemory(remaining: ["unrelated"], app: "owned")
        for name in ["owned_listener", "owned_talker"] {
            #expect(throws: (any Error).self) { try ROS2ResourceCleanup.checkSharedMemory(remaining: [name], app: "owned") }
        }
    }

    @Test func `cleanup refuses foreign resources and continues all remaining disposals`() async throws {
        var calls: [[String]] = []
        var removedSharedMemory = false
        let failures = await ROS2ResourceCleanup.perform(app: "owned", command: { argv in
            calls.append(argv)
            if argv.suffix(3) == ["containers", "ls", "-q"] { return "owned-observer\n" + ROS2HostRuntime.sidecar }
            if argv.contains("info") { return #"{"Labels":{"e2e.observer":"foreign"}}"# }
            if argv.suffix(4) == ["buildx", "ls", "--format", "{{.Name}}"] { throw CocoaError(.fileReadUnknown) }
            return ""
        }, removeSharedMemory: { removedSharedMemory = true })
        #expect(failures.count == 5)
        #expect(removedSharedMemory)
        #expect(!calls.contains { $0.contains("delete") || $0.contains("rm") })
        #expect(calls.contains { $0.suffix(3) == ["images", "ls", "-q"] })
    }

    @Test func `cleanup deletes only its exact resources and keeps failure diagnostics`() async throws {
        var calls: [[String]] = []
        let failures = await ROS2ResourceCleanup.perform(app: "owned", command: { argv in
            calls.append(argv)
            if argv.suffix(3) == ["containers", "ls", "-q"] { return "owned-observer\nforeign" }
            if argv.contains("info") { return #"{"Labels":{"e2e.observer":"owned"}}"# }
            if argv.suffix(2) == ["tasks", "ls"] { return "TASK PID STATUS\nowned-observer 42 RUNNING\nforeign 43 RUNNING" }
            if argv.suffix(2) == ["delete", "owned-observer"] { throw CocoaError(.fileWriteUnknown) }
            return ""
        }, removeSharedMemory: { throw CocoaError(.fileWriteNoPermission) })
        #expect(failures.count == 2)
        #expect(calls.contains { $0.suffix(4) == ["tasks", "delete", "--force", "owned-observer"] })
        #expect(!calls.contains { $0.last == "foreign" })
        #expect(calls.contains { $0.suffix(3) == ["images", "ls", "-q"] })
    }
}
