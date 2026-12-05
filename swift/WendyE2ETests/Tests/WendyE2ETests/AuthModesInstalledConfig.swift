import Foundation
import WendyE2ETesting

/// Local metadata prerequisite only. This does not validate held credentials,
/// tenant rights, Cloud issuance or a device binding.
enum AuthModesInstalledConfig {
    enum Failure: Error, Equatable { case isolatedLocalCLIRequired, invalidMetadata }

    static func validate(_ cli: WendyE2ESession, endpoint: String, tenant: String) throws {
        guard cli.machine.isLocal, cli.machine.os != .windows,
            WendyE2EEnvironment.isolation != .none,
            let directory = cli.env["WENDY_CONFIG_DIR"], directory.hasPrefix("/")
        else { throw Failure.isolatedLocalCLIRequired }

        // Do not let a decoder or filesystem error include the private document
        // in a thrown diagnostic. Inspect the scenario's installed copy only.
        do {
            let path = URL(fileURLWithPath: directory).appendingPathComponent("config.json")
            try validate(Data(contentsOf: path), endpoint: endpoint, tenant: tenant)
        } catch { throw Failure.invalidMetadata }
    }

    /// The recovery preflight supplies its saved-owner bytes, separately from
    /// the authenticated scenario's installed copy.
    static func validate(_ data: Data, endpoint: String, tenant: String) throws {
        do {
            guard
                let text = String(data: data, encoding: .utf8),
                let object = try AuthModesJSON.object(text)
                    as? [String: Any],
                let sessions = object["auth"] as? [Any], sessions.count == 1,
                let session = sessions[0] as? [String: Any],
                session["cloudGRPC"] as? String == endpoint,
                let certificates = session["certificates"] as? [Any], certificates.count == 1,
                let certificate = certificates[0] as? [String: Any],
                let principal = certificate["principalUri"] as? String,
                principal.hasPrefix("spiffe://wendy.sh/tenant/" + tenant + "/operator/")
            else { throw Failure.invalidMetadata }
        } catch { throw Failure.invalidMetadata }
    }
}
