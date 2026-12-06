#if os(Windows)
    import Testing
    import WendyE2EWorkspace

    @Suite
    struct PhysicalResourceTargetWindowsTests {
        @Test
        func `resolves a numeric external target and rejects loopback`() throws {
            #expect(try PhysicalResourceTarget.addresses("192.0.2.44:50051") == ["192.0.2.44"])
            #expect(throws: (any Error).self) {
                try PhysicalResourceTarget.addresses("127.0.0.1:50051")
            }
            #expect(throws: (any Error).self) {
                try PhysicalResourceTarget.addresses("device.localhost")
            }
        }
    }
#endif
