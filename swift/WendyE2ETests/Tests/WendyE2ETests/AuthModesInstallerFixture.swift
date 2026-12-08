import Foundation
import Testing

/// Local CLI state only; this fixture never starts an Agent or selects a disk.
enum AuthModesInstallerFixture {
    static func privateRoot() throws -> URL {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent(
            "auth-modes-installer-" + UUID().uuidString
        )
        try FileManager.default.createDirectory(
            at: root,
            withIntermediateDirectories: false,
            attributes: [.posixPermissions: 0o700]
        )
        return root
    }

    static func remove(_ root: URL) {
        do { try FileManager.default.removeItem(at: root) } catch {
            Issue.record(error, "Could not remove private installer state")
        }
    }
}
