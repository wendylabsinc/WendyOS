import Foundation
import Testing

@Suite struct LegacyServiceExitTests {
    enum Case: CaseIterable {
        case valid, delayed, apiOOM, dbNoCode, apiNoReason, numericZero, absent, wrongID, wrongApp,
            wrongService, nonzero, readFailure
    }

    @Test(arguments: Case.allCases) func checksEachOwnedService(_ condition: Case) async throws {
        let app = "e2e-res-11111111-2222-3333-4444-555555555555"
        var reads: [String: Int] = [:]
        var waits = 0
        func read(_ id: String) throws -> Data {
            let role = try #require(["db", "api"].first { app + "_" + $0 == id })
            reads[role, default: 0] += 1
            var labels: [String: Any] = [
                "sh.wendy/app.id": app, "sh.wendy/service": role, "sh.wendy/exit.code": "0",
                "sh.wendy/exit.reason": "exited",
            ]
            var actualID = id
            if condition == .delayed && reads[role, default: 0] < 6
                || (condition == .absent && role == "api")
            {
                labels.removeValue(forKey: "sh.wendy/exit.code")
                labels.removeValue(forKey: "sh.wendy/exit.reason")
            }
            if role == "db" && condition == .dbNoCode {
                labels.removeValue(forKey: "sh.wendy/exit.code")
            }
            if role == "api" {
                switch condition {
                case .apiOOM: labels["sh.wendy/exit.reason"] = "oom-killed"
                case .apiNoReason: labels.removeValue(forKey: "sh.wendy/exit.reason")
                case .numericZero: labels["sh.wendy/exit.code"] = 0
                case .nonzero: labels["sh.wendy/exit.code"] = "23"
                case .wrongID: actualID = app + "_db"
                case .wrongApp: labels["sh.wendy/app.id"] = app + "-peer"
                case .wrongService: labels["sh.wendy/service"] = "db"
                case .readFailure: throw AppTerminalError("ctr read failed")
                default: break
                }
            }
            return try JSONSerialization.data(withJSONObject: ["ID": actualID, "Labels": labels])
        }
        if condition == .valid || condition == .delayed {
            try await LegacyServiceExits.observe(app: app, read: read) { waits += 1 }
        } else {
            await #expect(throws: AppTerminalError.self) {
                try await LegacyServiceExits.observe(app: app, read: read) { waits += 1 }
            }
        }
        #expect(reads["db"] == (condition == .delayed ? 6 : 1))
        #expect(
            reads["api", default: 0]
                == (condition == .dbNoCode
                    ? 0 : condition == .delayed || condition == .absent ? 6 : 1)
        )
        #expect(waits == (condition == .delayed ? 10 : condition == .absent ? 5 : 0))
    }
}
