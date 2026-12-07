#if os(Linux) || os(macOS)
    import Testing

    @testable import SwiftE2ETestingCLI

    @Suite
    struct SourceRestartLoopbackTests {
        @Test
        func `accepts only a unique-shaped camera label`() {
            #expect(SourceRestartLoopback.isValidLabel("ci-lite-012345abcdef"))
            #expect(!SourceRestartLoopback.isValidLabel("short"))
            #expect(!SourceRestartLoopback.isValidLabel("ci-lite-has spaces"))
            #expect(!SourceRestartLoopback.isValidLabel("ci-lite-abcdefghijklmnopq"))
        }

        @Test
        func `requires the exact mutation site once`() throws {
            let source = "before\n\t\t\tdialAddrs = resolved\nafter\n"
            let staged = try SourceRestartLoopback.mutatedSource(source)
            #expect(
                staged
                    == "before\n\t\t\tdialAddrs = resolved\n\t\t\taddr = resolved[0]\n\t\t\tpinned = true\nafter\n"
            )
            #expect(throws: (any Error).self) {
                try SourceRestartLoopback.mutatedSource("dialAddrs = elsewhere\n")
            }
            #expect(throws: (any Error).self) {
                try SourceRestartLoopback.mutatedSource(
                    "\t\t\tdialAddrs = resolved\n\t\t\tdialAddrs = resolved\n"
                )
            }
        }

        @Test
        func `requires a clean normal pass`() {
            let pass = "--- PASS: \(SourceRestartLoopback.testName) (0.01s)\n"
            #expect(SourceRestartLoopback.normalRunPassed(pass))
            #expect(
                !SourceRestartLoopback.normalRunPassed(
                    "--- SKIP: \(SourceRestartLoopback.testName)\n"
                )
            )
            #expect(
                !SourceRestartLoopback.normalRunPassed(
                    "--- FAIL: \(SourceRestartLoopback.testName)\n"
                )
            )
            #expect(!SourceRestartLoopback.normalRunPassed("other test passed\n"))
        }

        @Test
        func `requires the stale address control to fail for its expected reason`() {
            let log =
                "--- FAIL: \(SourceRestartLoopback.testName) (10.00s)\nsource restart did not reconnect both channels\n"
            #expect(SourceRestartLoopback.staleAddressControlFailed(1, log: log))
            #expect(!SourceRestartLoopback.staleAddressControlFailed(0, log: log))
            #expect(
                !SourceRestartLoopback.staleAddressControlFailed(
                    1,
                    log: "--- FAIL: \(SourceRestartLoopback.testName)\nother error\n"
                )
            )
            #expect(
                !SourceRestartLoopback.staleAddressControlFailed(
                    1,
                    log:
                        "--- SKIP: \(SourceRestartLoopback.testName)\nsource restart did not reconnect both channels\n"
                )
            )
        }
    }
#endif
