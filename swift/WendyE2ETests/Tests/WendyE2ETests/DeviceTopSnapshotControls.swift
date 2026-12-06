import Foundation
import Testing

struct DeviceTopSnapshotControls {
    private let app = "e2e-control"
    private let json = """
        {"host":{"cpuCount":4,"memTotalBytes":12500000000,"memUsedBytes":641875968,"cpuPercent":2.4},
        "containers":[{"name":"e2e-control [group]","state":"running","cpuPercent":0,"memBytes":42000000}]}
        """
    private let plain = """
        CPU: 2.4%  MEM: 641.9 MB / 12.5 GB
        APP  STATE  CPU%  MEM
        e2e-control [group]  running  0.0  42.0 MB
          ↳ sibling  running  0.0  24.0 MB
          ↳ web  running  0.0  18.0 MB
        """
    private func facts(
        stopped: Bool = false,
        changePID: Bool = false,
        cpu: Int = 1000
    ) -> DeviceTopSnapshot.Facts {
        let web = DeviceTopSnapshot.Service(
            pid: changePID ? 2001 : 1001,
            cgroup: "/web",
            anonBytes: 12_000_000,
            currentBytes: 18_000_000,
            peakBytes: 19_000_000,
            cpuUsec: cpu
        )
        let sibling = DeviceTopSnapshot.Service(
            pid: 1002,
            cgroup: "/sibling",
            anonBytes: 20_000_000,
            currentBytes: 24_000_000,
            peakBytes: 25_000_000,
            cpuUsec: cpu
        )
        return .init(
            cpuCount: 4,
            memTotalBytes: 12_500_000_000,
            services: stopped ? [:] : ["web": web, "sibling": sibling]
        )
    }

    @Test func runningGroupRequiresMatchingHostTasksAndMetrics() throws {
        func verify(_ data: String, _ text: String, _ after: DeviceTopSnapshot.Facts) throws {
            try DeviceTopSnapshot.verify(
                app: app,
                state: "running",
                before: facts(),
                after: after,
                json: data,
                plain: text
            )
        }
        try verify(json, plain, facts())
        #expect(throws: AppTerminalError.self) { try verify(json, plain, facts(changePID: true)) }
        #expect(throws: AppTerminalError.self) { try verify(json, plain, facts(cpu: 1)) }
        for (old, new) in [
            ("42000000", "18000000"), ("42000000", "true"), ("42000000", "42000000.0"),
            ("12500000000", "123"), ("641875968", "0"), ("2.4", "101"), ("2.4", "false"),
            ("running", "stopped"), ("e2e-control [group]", "peer [group]"),
        ] {
            #expect(throws: AppTerminalError.self) {
                try verify(json.replacingOccurrences(of: old, with: new), plain, facts())
            }
        }
        for (old, new) in [
            ("CPU:", "cpu:"), ("APP", "\u{1b}[2JAPP"), ("12.5 GB", "1.0 GB"),
            ("24.0 MB", "18.0 MB"), ("42.0 MB", "39.0 MB"), ("18.0 MB", "0.0 GB"),
            ("↳ sibling", "↳ web"), ("↳ web", "↳"), ("↳ web", "foreign\n↳ web"),
            ("0.0  18", "0.1  18"), ("[group]", "[group] extra"),
        ] {
            #expect(throws: AppTerminalError.self) {
                try verify(json, plain.replacingOccurrences(of: old, with: new), facts())
            }
        }
        let active = plain.replacingOccurrences(of: "0.0  42", with: "0.2  42")
            .replacingOccurrences(of: "0.0  24", with: "0.1  24").replacingOccurrences(
                of: "0.0  18",
                with: "0.2  18"
            )
        try verify(json, active, facts(cpu: 2000))
        #expect(throws: AppTerminalError.self) {
            try verify(
                json,
                active.replacingOccurrences(of: "0.2  42", with: "2.0  42"),
                facts(cpu: 2000)
            )
        }
    }

    @Test func stoppedGroupRequiresNoLiveMetrics() throws {
        let data = json.replacingOccurrences(of: "running", with: "stopped").replacingOccurrences(
            of: "42000000",
            with: "0"
        )
        let text = plain.replacingOccurrences(
            of: #"running  0\.0  [0-9.]+ MB"#,
            with: "stopped  —  —",
            options: .regularExpression
        )
        func verify(_ data: String, _ text: String) throws {
            try DeviceTopSnapshot.verify(
                app: app,
                state: "stopped",
                before: facts(stopped: true),
                after: facts(stopped: true),
                json: data,
                plain: text
            )
        }
        try verify(data, text)
        #expect(throws: AppTerminalError.self) {
            try verify(data, text.replacingOccurrences(of: "—", with: "0"))
        }
        #expect(throws: AppTerminalError.self) {
            try verify(
                data.replacingOccurrences(of: #""cpuPercent":0"#, with: #""cpuPercent":1"#),
                text
            )
        }
    }
}
