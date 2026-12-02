import Testing

/// Controlled receipt inputs, not an Agent run or a source of native counters.
@Suite
struct AuthModesAgentLifetimeTests {
    private let meta = String(repeating: "a", count: 32)

    @Test
    func `counter belongs to exactly one recorded PID and bounded lifetime`() throws {
        let file = "covcounters.\(meta).43210.150"
        let actual = try AuthModesAgentLifetime.counter(
            files: [file, "covcounters.\(meta).43211.150"],
            pid: 43210,
            startTicks: 7,
            registeredNs: 100,
            reapedNs: 200
        )
        #expect(actual.file == file && actual.metadata == meta)
    }

    @Test
    func `duplicate stale late or malformed counters are refused`() {
        let valid = "covcounters.\(meta).43210.150"
        for files in [
            [], [valid, valid], [valid, "covcounters.\(meta).43210.160"],
            ["covcounters.\(meta).43210.99"], ["covcounters.\(meta).43210.201"],
            ["covcounters.\(meta).43210.invalid"], [valid + ".extra"],
        ] {
            #expect(throws: AuthModesAgentLifetime.Failure.self) {
                try AuthModesAgentLifetime.counter(
                    files: files,
                    pid: 43210,
                    startTicks: 7,
                    registeredNs: 100,
                    reapedNs: 200
                )
            }
        }
    }

    @Test
    func `missing process birth or invalid time bounds cannot claim a capture`() {
        for (ticks, start, end) in [
            (UInt64(0), Int64(100), Int64(200)), (7, 0, 200), (7, 200, 100),
        ] {
            #expect(throws: AuthModesAgentLifetime.Failure.self) {
                try AuthModesAgentLifetime.counter(
                    files: ["covcounters.\(meta).43210.150"],
                    pid: 43210,
                    startTicks: ticks,
                    registeredNs: start,
                    reapedNs: end
                )
            }
        }
    }
}
