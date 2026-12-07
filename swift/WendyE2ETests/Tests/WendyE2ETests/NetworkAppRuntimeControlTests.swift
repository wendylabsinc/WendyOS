import Testing

@Suite
struct NetworkAppRuntimeControlTests {
    @Test
    func `reads the task and shim identities from a recorded receipt`() throws {
        #expect(
            try NetworkAppRuntime.processIdentities(
                in: #"{"process":[42,100],"shim":[43,101],"netns":55}"#
            ) == [[42, 100], [43, 101]]
        )
    }

    @Test(arguments: [
        "not JSON",
        #"{"process":[42,100]}"#,
        #"{"process":[1,100],"shim":[43,101]}"#,
        #"{"process":[42,0],"shim":[43,101]}"#,
        #"{"process":[42,100,200],"shim":[43,101]}"#,
    ])
    func `rejects incomplete or invalid process receipts`(_ receipt: String) throws {
        #expect(throws: NetworkAppRuntime.Failure.self) {
            try NetworkAppRuntime.processIdentities(in: receipt)
        }
    }

    @Test
    func `selects the exact running task from a containerd inventory`() throws {
        #expect(
            try NetworkAppRuntime.runningTaskPID(
                in: "TASK PID STATUS\nnetwork-host-web 42 RUNNING\nother 50 RUNNING\n",
                named: "network-host-web"
            ) == 42
        )
    }

    @Test(arguments: [
        "not a task table",
        "TASK PID STATUS\nother 50 RUNNING\n",
        "TASK PID STATUS\nnetwork-host-web 1 RUNNING\n",
        "TASK PID STATUS\nnetwork-host-web 42 STOPPED\n",
        "TASK PID STATUS\nnetwork-host-web 42 RUNNING\nnetwork-host-web 43 RUNNING\n",
        "TASK PID STATUS\nnetwork-host-web invalid RUNNING\n",
    ])
    func `rejects malformed or ambiguous task inventories`(_ inventory: String) throws {
        #expect(throws: NetworkAppRuntime.Failure.self) {
            try NetworkAppRuntime.runningTaskPID(in: inventory, named: "network-host-web")
        }
    }

    @Test
    func `reads service identities from saved network state`() throws {
        #expect(
            try NetworkAppRuntime.savedServices(
                in: #"{"api":{"process":[42,100],"netns":55,"ip":"10.0.0.2","ifindex":8,"gateway":"10.0.0.1"}}"#
            ) == ["api": .init(process: [42, 100], netns: 55, ip: "10.0.0.2", ifindex: 8)]
        )
    }

    @Test(arguments: [
        "not JSON",
        #"{"api":{"process":[42],"netns":55,"ip":"10.0.0.2","ifindex":8}}"#,
        #"{"api":{"process":[42,100,200],"netns":55,"ip":"10.0.0.2","ifindex":8}}"#,
        #"{"api":{"process":[1,100],"netns":55,"ip":"10.0.0.2","ifindex":8}}"#,
        #"{"api":{"process":[42,0],"netns":55,"ip":"10.0.0.2","ifindex":8}}"#,
        #"{"api":{"process":[42,100],"netns":0,"ip":"10.0.0.2","ifindex":8}}"#,
        #"{"api":{"process":[42,100],"netns":55,"ip":"","ifindex":8}}"#,
        #"{"api":{"process":[42,100],"netns":55,"ip":"10.0.0.2","ifindex":0}}"#,
        #"{"api":{"process":[42,100],"netns":"55","ip":"10.0.0.2","ifindex":8}}"#,
    ])
    func `rejects malformed saved network state`(_ state: String) throws {
        #expect(throws: NetworkAppRuntime.Failure.self) {
            try NetworkAppRuntime.savedServices(in: state)
        }
    }

    @Test
    func `reads names from a containerd task inventory`() throws {
        #expect(
            try NetworkAppRuntime.taskNames(
                in: "TASK PID STATUS\nnetwork-api 42 STOPPED\nnetwork-worker 43 STOPPED\n"
            ) == ["network-api", "network-worker"]
        )
    }

    @Test(arguments: [
        "not a task table",
        "TASK PID STATUS\nnetwork-api 42\n",
        "TASK PID STATUS\nnetwork-api invalid STOPPED\n",
    ])
    func `rejects malformed containerd task inventories`(_ inventory: String) throws {
        #expect(throws: NetworkAppRuntime.Failure.self) {
            try NetworkAppRuntime.taskNames(in: inventory)
        }
    }
}
