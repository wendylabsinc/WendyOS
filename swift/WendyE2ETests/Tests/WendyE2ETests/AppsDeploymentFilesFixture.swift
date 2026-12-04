import Foundation
import WendyE2ETesting

/// Session-owned evidence only. These files never substitute for Cloud/device observations.
enum AppsDeploymentFilesFixture {
    static func writeLedger(_ cli: WendyE2ESession, text: String) throws {
        try AppsFixtureFiles.withRoot(cli) {
            try $0.overwrite(Data(text.utf8), to: "owned-resources.txt")
        }
    }

    static func appendLedger(_ cli: WendyE2ESession, line: String) throws {
        try AppsFixtureFiles.withRoot(cli) {
            try $0.append(Data((line + "\n").utf8), to: "owned-resources.txt")
        }
    }

    static func appliedReceipt(
        _ cli: WendyE2ESession,
        app: String,
        asset: String
    ) throws -> AppsDeploymentFixture.AppliedReceipt? {
        try AppsFixtureFiles.withRoot(cli) { files in
            guard
                let data = try files.readIfPresent(
                    receiptPath(app: app, asset: asset),
                    ignoreUnreadable: true
                )
            else { return nil }
            // Preserve the old cat stdout's lossy UTF-8 conversion and best-effort
            // JSON decoding. A malformed hint is not fresh runtime evidence.
            let text = String(decoding: data, as: UTF8.self)
            return try? JSONDecoder().decode(
                AppsDeploymentFixture.AppliedReceipt.self,
                from: Data(text.utf8)
            )
        }
    }

    static func recordApplied(
        _ cli: WendyE2ESession,
        app: String,
        asset: String,
        receipt: AppsDeploymentFixture.AppliedReceipt
    ) throws {
        try AppsFixtureFiles.withRoot(cli) { files in
            try files.overwrite(
                JSONEncoder().encode(receipt),
                to: receiptPath(app: app, asset: asset)
            )
        }
    }

    static func hasDetachedMarker(_ cli: WendyE2ESession) throws -> Bool {
        try AppsFixtureFiles.withRoot(cli) { files in
            try files.regularFileExists("detached-owned-app")
                || files.regularFileExists("direct-owned-app")
        }
    }

    static func receiptPath(app: String, asset: String) -> String {
        "last-applied-\(app)-\(asset).json"
    }
}
