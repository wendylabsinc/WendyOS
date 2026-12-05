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
}
