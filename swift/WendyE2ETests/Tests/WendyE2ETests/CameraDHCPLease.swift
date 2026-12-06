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

    enum Mode: String { case lease, competition, cidr }

    static func verify(_ observations: Data, in directory: URL, mode: Mode) throws -> Data {
        struct Observation: Decodable {
            let client, serverCIDR: String
            let competingServer, competingClientAddress, blockedDetail: String?
            let permitted: [String]?
            let initialSnapshot, retainedSnapshot: Snapshot
        }
        let receipt = try JSONDecoder().decode(Observation.self, from: observations)
        guard receipt.serverCIDR.hasSuffix("/24") else { throw CameraDHCPExchange.Invalid("Invalid DHCP server CIDR") }
        func capture(_ name: String) throws -> [CameraDHCPExchange.Packet] {
            try CameraDHCPExchange.packets(Data(contentsOf: directory.appendingPathComponent(name)))
        }
        let rows = try capture("initial.pcap")
        let xid = try CameraDHCPExchange.transaction(
            rows, client: clientMAC, address: receipt.client, server: String(receipt.serverCIDR.dropLast(3)), source: serverMAC
        )
        switch mode {
        case .competition:
            guard receipt.competingServer == "192.0.2.1", let address = receipt.competingClientAddress,
                  receipt.blockedDetail?.lowercased().contains("competing dhcp") == true,
                  receipt.permitted == ["camera0"] else {
                throw CameraDHCPExchange.Invalid("Camera port did not retain permission and report competing DHCP")
            }
            try CameraDHCPExchange.competition(
                trigger: capture("foreign-offer.pcap"), subsequent: capture("foreign-only.pcap"),
                client: nextMAC, address: address, agentMAC: serverMAC
            )
        case .lease:
            try CameraDHCPExchange.withdrawn(capture("disabled.pcap"), client: nextMAC)
        case .cidr:
            break
        }
        try receipt.initialSnapshot.requireLease(for: receipt.client)
        try receipt.retainedSnapshot.requireLease(for: receipt.client)

        // Preserve and compare every persisted reservation field, including optional metadata.
        guard var result = try JSONSerialization.jsonObject(with: observations) as? [String: Any],
              let initial = result.removeValue(forKey: "initialSnapshot") as? [String: Any],
              let retained = result.removeValue(forKey: "retainedSnapshot") as? [String: Any],
              let entry = (initial["matching"] as? [NSDictionary])?.first,
              let final = (retained["matching"] as? [NSDictionary])?.first,
              entry == final else { throw CameraDHCPExchange.Invalid("Reservation changed on withdrawal") }
        for key in ["competingClientAddress", "blockedDetail", "permitted"] {
            result.removeValue(forKey: key)
        }
        result["lease"] = entry
        result["retained"] = final
        result["xid"] = String(format: "%08x", xid)
        return try JSONSerialization.data(withJSONObject: result, options: [.sortedKeys])
    }
}
