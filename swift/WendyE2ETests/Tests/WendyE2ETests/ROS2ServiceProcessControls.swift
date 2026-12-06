import Testing

struct ROS2ServiceProcessControls {
    typealias Observation = ROS2ServiceProcesses

    @Test func rejectsRestartsRoleSwapsAndDuplicateProcesses() throws {
        let talker = Observation.Lifetime(pid: 8, startTicks: 24)
        let listener = Observation.Lifetime(pid: 16, startTicks: 40)
        let before = ["talker": talker, "listener": listener]
        let inspected = ["talker": 8, "listener": 16]
        try Observation.checkLifetimes(before, before, inspected: inspected)
        for changed in [
            ["talker": Observation.Lifetime(pid: 8, startTicks: 25), "listener": listener],
            ["talker": listener, "listener": talker],
        ] {
            #expect(throws: Observation.Invalid.self) {
                try Observation.checkLifetimes(before, changed, inspected: inspected)
            }
        }
        #expect(throws: Observation.Invalid.self) {
            try Observation.checkLifetimes(before, before, inspected: ["talker": 8, "listener": 8])
        }
    }

    @Test func verifiesHostNetworkAndIndependentIPC() throws {
        let net = Observation.FileID(device: 4, inode: 12)
        let other = Observation.FileID(device: 4, inode: 16)
        let talker = Observation.Namespaces(network: net, ipc: net, sharedMemory: nil)
        let listener = Observation.Namespaces(network: net, ipc: other, sharedMemory: nil)
        try Observation.checkNamespaces(talker, listener, deviceNetwork: net)
        #expect(throws: Observation.Invalid.self) { try Observation.checkNamespaces(talker, listener, deviceNetwork: other) }
        #expect(throws: Observation.Invalid.self) { try Observation.checkNamespaces(talker, talker, deviceNetwork: net) }
    }

    @Test func sharedIPCRequiresMatchingNetworkIPCAndSharedMemory() throws {
        let id = Observation.FileID(device: 1, inode: 4)
        let other = Observation.FileID(device: 2, inode: 4)
        let talker = Observation.Namespaces(network: id, ipc: id, sharedMemory: id)
        try Observation.checkNamespaces(talker, talker, deviceNetwork: nil)
        for listener in [
            Observation.Namespaces(network: other, ipc: id, sharedMemory: id),
            Observation.Namespaces(network: id, ipc: other, sharedMemory: id),
            Observation.Namespaces(network: id, ipc: id, sharedMemory: other),
            Observation.Namespaces(network: id, ipc: id, sharedMemory: nil),
        ] {
            #expect(throws: Observation.Invalid.self) { try Observation.checkNamespaces(talker, listener, deviceNetwork: nil) }
        }
    }
}
