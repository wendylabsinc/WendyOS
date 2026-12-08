#if os(Linux)
    import Testing
    struct AuthModesSudoCaptureControls {
        @Test
        func `sudo capture binds receipt counter and metadata and retains interrupted receipt`()
            throws
        {
            let hash = String(repeating: "a", count: 32)
            let receipt = "invocation.123.100"
            let counter = "covcounters.\(hash).123.101"
            let meta = "covmeta.\(hash)"
            let valid = try AuthModesSudoFixture.captureNames([receipt, counter, meta])
            #expect(valid.pid == 123 && valid.complete && valid.selected.count == 3)
            let interrupted = try AuthModesSudoFixture.captureNames([receipt, meta])
            #expect(!interrupted.complete && interrupted.selected == [receipt])
            for bad in [
                [], [counter, meta], [receipt, "invocation.124.100"], [receipt, counter],
                [receipt, counter, meta, "unrelated"],
                [receipt, "covcounters.\(hash).124.101", meta],
                [receipt, "covcounters.\(hash).123.99", meta], ["invocation.bad.100"],
                [receipt, "covcounters.bad.123.101"],
            ] {
                #expect(throws: (any Error).self) { try AuthModesSudoFixture.captureNames(bad) }
            }
        }
    }
#endif
