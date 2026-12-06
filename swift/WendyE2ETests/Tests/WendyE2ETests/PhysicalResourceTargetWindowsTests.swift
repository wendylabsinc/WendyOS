#if os(Windows)
    import Testing
    import WendyE2EWorkspace

    @Suite struct PhysicalResourceTargetWindowsTests {
        @Test func rejectsEveryLoopbackOrUnspecifiedAnswer() throws {
            for selector in [
                "localhost", "localhost.", "LOCALHOST", "127.0.0.1", "127.1",
                "0.0.0.0", "::", "::1", "[::1]:50051", "::ffff:127.0.0.1",
                "::ffff:0.0.0.0", "192.0.2.1:0", "192.0.2.1:65536",
                "[2001:db8::1]trailing", "192.0.2.1\0bad",
            ] {
                #expect(throws: PhysicalResourceTarget.Invalid.self) {
                    try PhysicalResourceTarget.addresses(selector)
                }
            }
        }

        @Test func resolvesNumericPhysicalTargetsAndCanonicalizesMappedIPv4() throws {
            #expect(try PhysicalResourceTarget.addresses("192.0.2.44:50051") == ["192.0.2.44"])
            #expect(try PhysicalResourceTarget.addresses("::ffff:192.0.2.44") == ["192.0.2.44"])
            #expect(
                try PhysicalResourceTarget.addresses("[2001:db8::1]:50051") == ["2001:db8::1"]
            )
        }

        @Test func rejectsMixedPhysicalAndLoopbackDNSAnswers() throws {
            #expect(throws: PhysicalResourceTarget.Invalid.self) {
                try PhysicalResourceTarget.addresses(
                    ipv4: [[192, 0, 2, 44]],
                    ipv6: [[UInt8](repeating: 0, count: 15) + [1]]
                )
            }
        }
    }
#endif
