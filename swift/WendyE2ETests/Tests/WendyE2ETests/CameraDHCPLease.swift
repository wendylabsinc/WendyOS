import Foundation

enum CameraDHCPLease {
    private static let clientMAC = "02:70:00:00:00:02"
    private static let serverMAC = "02:70:00:00:00:01"
    private static let nextMAC = "02:70:00:00:00:12"

    struct Entry: Decodable {
        let address, mac: String
        let expiresAfterBootNanos: Int64
        let quarantined: Bool?
    }

    struct Snapshot: Decodable {
        let version: Int
        let bootId, currentBoot: String
        let now: Int64
        let matching: [Entry]

        func requireLease(for address: String) throws {
            guard version == 2, !bootId.isEmpty, bootId == currentBoot, matching.count == 1,
                  let entry = matching.first, entry.mac == clientMAC, entry.address == address,
                  entry.quarantined != true, now >= 0, entry.expiresAfterBootNanos > now,
                  entry.expiresAfterBootNanos - now <= 43_200_000_000_000 else {
                throw CameraDHCPExchange.Invalid("Invalid persisted camera DHCP lease")
            }
        }
    }

    static func verify(_ observations: Data, in directory: URL) throws -> Data {
        struct Observation: Decodable {
            let client, serverCIDR: String
            let initialSnapshot, retainedSnapshot: Snapshot
        }
        let receipt = try JSONDecoder().decode(Observation.self, from: observations)
        guard receipt.serverCIDR.hasSuffix("/24") else { throw CameraDHCPExchange.Invalid("Invalid DHCP server CIDR") }
        let rows = try CameraDHCPExchange.packets(Data(contentsOf: directory.appendingPathComponent("initial.pcap")))
        let xid = try CameraDHCPExchange.transaction(
            rows, client: clientMAC, address: receipt.client, server: String(receipt.serverCIDR.dropLast(3)), source: serverMAC
        )
        let disabled = try CameraDHCPExchange.packets(Data(contentsOf: directory.appendingPathComponent("disabled.pcap")))
        try CameraDHCPExchange.withdrawn(disabled, client: nextMAC)
        try receipt.initialSnapshot.requireLease(for: receipt.client)
        try receipt.retainedSnapshot.requireLease(for: receipt.client)

        // Preserve and compare every persisted reservation field, including optional metadata.
        guard var result = try JSONSerialization.jsonObject(with: observations) as? [String: Any],
              let initial = result.removeValue(forKey: "initialSnapshot") as? [String: Any],
              let retained = result.removeValue(forKey: "retainedSnapshot") as? [String: Any],
              let entry = (initial["matching"] as? [NSDictionary])?.first,
              let final = (retained["matching"] as? [NSDictionary])?.first,
              entry == final else { throw CameraDHCPExchange.Invalid("Reservation changed on withdrawal") }
        result["lease"] = entry
        result["retained"] = final
        result["xid"] = String(format: "%08x", xid)
        return try JSONSerialization.data(withJSONObject: result, options: [.sortedKeys])
    }
}
