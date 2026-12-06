import Foundation

enum CameraDHCPExchange {
    struct Invalid: Error, CustomStringConvertible {
        let description: String
        init(_ text: String) { description = text }
    }

    struct Packet: Equatable {
        let kind: UInt8
        let xid: UInt32
        let mac, source, address: String
        let server, requested: String?
    }

    static func packets(_ data: Data) throws -> [Packet] {
        let bytes = [UInt8](data)
        guard (24...2_000_000).contains(bytes.count) else { throw Invalid("Invalid DHCP capture size") }
        let little: Bool
        switch Array(bytes.prefix(4)) {
        case [0xd4, 0xc3, 0xb2, 0xa1]: little = true
        case [0xa1, 0xb2, 0xc3, 0xd4]: little = false
        default: throw Invalid("Expected classic pcap")
        }
        func pcapWord(_ offset: Int) -> Int {
            let word = bytes[offset..<offset + 4]
            return (little ? Array(word.reversed()) : Array(word)).reduce(0) { ($0 << 8) | Int($1) }
        }
        guard pcapWord(20) == 1 else { throw Invalid("Expected Ethernet capture") }
        var result: [Packet] = []
        var cursor = 24
        while cursor < bytes.count {
            guard bytes.count - cursor >= 16 else { throw Invalid("Truncated pcap record") }
            let length = pcapWord(cursor + 8)
            guard length == pcapWord(cursor + 12), length > 0, length <= bytes.count - cursor - 16 else {
                throw Invalid("Truncated captured frame")
            }
            cursor += 16
            try result.append(packet(Array(bytes[cursor..<cursor + length])))
            cursor += length
        }
        return result
    }

    private static func packet(_ frame: [UInt8]) throws -> Packet {
        let hex = Array("0123456789abcdef".utf8)
        func mac(_ at: Int) -> String {
            frame[at..<at + 6].map { String(decoding: [hex[Int($0 >> 4)], hex[Int($0 & 15)]], as: UTF8.self) }
                .joined(separator: ":")
        }
        func ipv4(_ at: Int) -> String { frame[at..<at + 4].map(String.init).joined(separator: ".") }
        func word(_ at: Int) -> Int { Int(frame[at]) << 8 | Int(frame[at + 1]) }

        guard frame.count >= 34, word(12) == 0x0800, frame[14] >> 4 == 4, frame[23] == 17 else {
            throw Invalid("Expected Ethernet IPv4 UDP")
        }
        let header = 4 * Int(frame[14] & 15)
        let udp = 14 + header
        guard header >= 20, udp + 8 <= frame.count else { throw Invalid("Truncated IPv4 header") }
        let fromClient = word(udp) == 68 && word(udp + 2) == 67
        guard fromClient || (word(udp) == 67 && word(udp + 2) == 68) else { throw Invalid("Unexpected DHCP ports") }
        let boot = udp + 8, end = udp + word(udp + 4)
        guard end <= frame.count, end >= boot + 240, frame[boot] == (fromClient ? 1 : 2),
              frame[boot + 1] == 1, frame[boot + 2] == 6,
              frame[boot + 236..<boot + 240].elementsEqual([99, 130, 83, 99]) else {
            throw Invalid("Invalid BOOTP packet")
        }
        var index = boot + 240
        var kind: UInt8?
        var server, requested: String?
        while index < end {
            let tag = frame[index]
            index += 1
            if tag == 255 { break }
            if tag == 0 { continue }
            guard index < end else { throw Invalid("Missing DHCP option size") }
            let size = Int(frame[index])
            index += 1
            guard size <= end - index else { throw Invalid("Truncated DHCP option") }
            switch tag {
            case 53:
                guard size == 1 else { throw Invalid("Invalid DHCP message type") }
                kind = frame[index]
            case 50, 54:
                guard size == 4 else { throw Invalid("Invalid DHCP address option") }
                if tag == 50 { requested = ipv4(index) } else { server = ipv4(index) }
            default: break
            }
            index += size
        }
        guard let kind else { throw Invalid("Missing DHCP message type") }
        let xid = frame[boot + 4..<boot + 8].reduce(UInt32(0)) { ($0 << 8) | UInt32($1) }
        return Packet(kind: kind, xid: xid, mac: mac(boot + 28), source: mac(6), address: ipv4(boot + 16),
                      server: server, requested: requested)
    }

    static func transaction(_ rows: [Packet], client: String, address: String, server: String, source: String) throws -> UInt32 {
        var next: [UInt32: UInt8] = [:]
        for p in rows where p.mac == client {
            if p.kind == 1 && p.source == client {
                if next[p.xid] == nil { next[p.xid] = 2 }
                continue
            }
            guard p.kind == next[p.xid], p.server == server else { continue }
            switch p.kind {
            case 2 where p.source == source && p.address == address && p.requested == nil: next[p.xid] = 3
            case 3 where p.source == client && p.address == "0.0.0.0" && p.requested == address: next[p.xid] = 5
            case 5 where p.source == source && p.address == address && p.requested == nil: return p.xid
            default: continue
            }
        }
        throw Invalid("No matching ordered DHCP lease exchange for " + client)
    }

    static func competition(trigger: [Packet], subsequent: [Packet], client: String, address: String, agentMAC: String) throws {
        let competitorMAC = "02:70:00:00:00:03"
        let server = "192.0.2.1"
        guard trigger.contains(where: { $0.kind == 1 && $0.source == client && $0.mac == client }),
              trigger.contains(where: { [2, 5].contains($0.kind) && $0.source == competitorMAC && $0.mac == client && $0.server == server })
        else { throw Invalid("Missing discovery or incoming competing DHCP reply") }

        // A valid competing lease can coexist with an Agent reply on a different transaction.
        guard !subsequent.contains(where: { [2, 5, 6].contains($0.kind) && $0.source == agentMAC }) else {
            throw Invalid("Agent still answers after observing the competing server")
        }
        _ = try transaction(subsequent, client: client, address: address, server: server, source: competitorMAC)
    }

    static func withdrawn(_ rows: [Packet], client: String) throws {
        guard rows.contains(where: { $0.kind == 1 && $0.source == client && $0.mac == client }) else {
            throw Invalid("Missing post-disable client discovery")
        }
        guard !rows.contains(where: { [2, 5, 6].contains($0.kind) }) else { throw Invalid("DHCP replied after disable") }
    }
}
