import Foundation
import WendyE2ETesting

enum LegacyServiceExits {
    static func requireClean(_ cli: WendyE2ESession, app: String) async throws {
        #if os(Linux)
            guard cli.machine.isLocal, cli.machine.os == .linux else {
                throw AppTerminalError("Service exit observation requires the managed Linux CLI")
            }
            try await observe(app: app) { id in
                let result = try await cli.run(
                    executable: "/usr/bin/env",
                    arguments: HTTPAppFixture.managedContainerd + ["containers", "info", id],
                    timeoutSeconds: 5,
                    requireUTF8: true
                )
                guard result.status.isSuccess else {
                    throw AppTerminalError("Read service exit for \(id): \(result.status)")
                }
                return Data(result.stdout.utf8)
            } wait: {
                try await Task.sleep(for: .seconds(1))
            }
        #else
            throw AppTerminalError("Service exit metadata requires the private Linux containerd")
        #endif
    }

    static func observe(
        app: String,
        read: (String) async throws -> Data,
        wait: () async throws -> Void
    ) async throws {
        let suffix = String(app.dropFirst(8))
        guard app.hasPrefix("e2e-res-"), UUID(uuidString: suffix)?.uuidString.lowercased() == suffix
        else {
            throw AppTerminalError("Expected the owned resource fixture app")
        }
        for role in ["db", "api"] {
            let id = app + "_" + role
            for attempt in 1...6 {
                let info = try await JSONSerialization.jsonObject(with: read(id)) as? [String: Any]
                guard info?["ID"] as? String == id, let labels = info?["Labels"] as? [String: Any],
                    labels["sh.wendy/app.id"] as? String == app,
                    labels["sh.wendy/service"] as? String == role
                else {
                    throw AppTerminalError("Unexpected container identity for " + id)
                }
                let code = labels["sh.wendy/exit.code"]
                let reason = labels["sh.wendy/exit.reason"]
                if (code == nil || code is NSNull) && (reason == nil || reason is NSNull)
                    && attempt < 6
                {
                    try await wait()
                    continue
                }
                guard code as? String == "0", reason as? String == "exited" else {
                    throw AppTerminalError(
                        "\(id) has no recorded clean exit, code=\(String(describing: code)), reason=\(String(describing: reason))"
                    )
                }
                print("\(id): exit.code=0, exit.reason=exited")
                break
            }
        }
    }
}
