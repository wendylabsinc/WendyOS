import Foundation

/// Public identity observed by the disposable Dev enrollment scenario.
package struct DevEnrollmentAsset: Equatable, Sendable {
    package struct Mismatch: Error {}

    package let name, assetID, deviceID, principal, selector: String

    package init(
        name: String,
        assetID: String,
        principal: String,
        tenant: String,
        endpoint: String
    ) throws {
        guard !name.isEmpty, Self.validID(assetID) else { throw Mismatch() }
        self.name = name
        self.assetID = assetID
        deviceID = try Self.deviceID(principal: principal, tenant: tenant)
        self.principal = principal
        selector = "cloud://\(endpoint)/tenant/\(tenant)/asset/\(assetID)"
    }

    package init(
        issued text: String,
        name: String,
        tenant: String,
        endpoint: String,
        existingAssetIDs: Set<String> = []
    ) throws {
        let matches = text.matches(
            of: #/Device enrolled \(name: ([^,\n]+), identity: ([^,\n]+), asset: ([^)\n]+)\)\./#
        )
        guard matches.count == 1, let match = matches.first, match.1 == name else {
            throw Mismatch()
        }
        let assetID = String(match.3)
        guard !existingAssetIDs.contains(assetID) else { throw Mismatch() }
        try self.init(
            name: name,
            assetID: assetID,
            principal: String(match.2),
            tenant: tenant,
            endpoint: endpoint
        )
    }

    /// Keep the original inventory so an issuance response cannot claim a neighbor's existing asset.
    package static func beforeEnrollment(
        _ rows: [[String: Any]],
        name: String
    ) throws -> Set<String> {
        guard !name.isEmpty else { throw Mismatch() }
        return try Set(
            rows.map { row in
                guard row["name"] as? String != name, let id = row["id"] as? String else {
                    throw Mismatch()
                }
                return id
            }
        )
    }

    package func selected(in rows: [[String: Any]]) throws -> [String: String] {
        let matches = rows.filter { $0["name"] as? String == name }
        guard matches.count == 1, let row = matches.first,
            row["id"] as? String == assetID, row["pkiDeviceName"] as? String == deviceID,
            row["selector"] as? String == selector
        else { throw Mismatch() }
        return ["name": name, "id": assetID, "pkiDeviceName": deviceID, "selector": selector]
    }

    package func requireRetired(from rows: [[String: Any]]) throws {
        guard
            !rows.contains(where: {
                $0["id"] as? String == assetID || $0["name"] as? String == name
            })
        else {
            throw Mismatch()
        }
    }

    package static func deviceID(principal: String, tenant: String) throws -> String {
        let prefix = "spiffe://wendy.sh/tenant/\(tenant)/device/"
        guard principal.hasPrefix(prefix) else { throw Mismatch() }
        let id = String(principal.dropFirst(prefix.count))
        guard validID(id) else { throw Mismatch() }
        return id
    }

    package static func validID(_ value: String) -> Bool {
        UUID(uuidString: value)?.uuidString.lowercased() == value
            && value != "00000000-0000-0000-0000-000000000000"
    }
}
