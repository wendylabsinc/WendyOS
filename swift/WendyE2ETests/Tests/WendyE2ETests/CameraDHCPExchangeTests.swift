import Foundation
import Testing

struct CameraDHCPExchangeTests {
    private let client = "02:70:00:00:00:02"
    private let agent = "02:70:00:00:00:01"
    private let address = "10.98.0.50"
    private let server = "10.98.0.1"

    @Test func requiresAnOrderedExchangeFromOneServerForOneClientTransaction() throws {
        typealias P = CameraDHCPExchange.Packet
        let discover = P(kind: 1, xid: 42, mac: client, source: client, address: "0.0.0.0", server: nil, requested: nil)
        let offer = P(kind: 2, xid: 42, mac: client, source: agent, address: address, server: server, requested: nil)
        let request = P(kind: 3, xid: 42, mac: client, source: client, address: "0.0.0.0", server: server, requested: address)
        let ack = P(kind: 5, xid: 42, mac: client, source: agent, address: address, server: server, requested: nil)
        func xid(_ rows: [P]) throws -> UInt32 {
            try CameraDHCPExchange.transaction(rows, client: client, address: address, server: server, source: agent)
        }
        #expect(try xid([discover, discover, offer, request, ack]) == 42)
        for invalid in [[discover, request, ack], [discover, offer, ack], [discover, offer, request],
                        [discover, offer, ack, request], [discover]] {
            #expect(throws: CameraDHCPExchange.Invalid.self) { try xid(invalid) }
        }
        for bad in [
            P(kind: 2, xid: 43, mac: client, source: agent, address: address, server: server, requested: nil),
            P(kind: 2, xid: 42, mac: agent, source: agent, address: address, server: server, requested: nil),
            P(kind: 2, xid: 42, mac: client, source: client, address: address, server: server, requested: nil),
            P(kind: 2, xid: 42, mac: client, source: agent, address: server, server: server, requested: nil),
            P(kind: 2, xid: 42, mac: client, source: agent, address: address, server: address, requested: nil),
        ] {
            #expect(throws: CameraDHCPExchange.Invalid.self) { try xid([discover, bad, request, ack]) }
        }
        try CameraDHCPExchange.withdrawn([discover], client: client)
        #expect(throws: CameraDHCPExchange.Invalid.self) { try CameraDHCPExchange.withdrawn([], client: client) }
        for kind: UInt8 in [2, 5, 6] {
            let unrelated = P(kind: kind, xid: 2, mac: agent, source: agent, address: server, server: nil, requested: nil)
            #expect(throws: CameraDHCPExchange.Invalid.self) { try CameraDHCPExchange.withdrawn([discover, unrelated], client: client) }
        }
    }

    @Test func requiresIncomingCompetitorAndRejectsAgentRepliesOnAnyTransaction() throws {
        typealias P = CameraDHCPExchange.Packet
        let peer = "02:70:00:00:00:03"
        let server = "192.0.2.1"
        let address = "192.0.2.90"
        let discover = P(kind: 1, xid: 42, mac: client, source: client, address: "0.0.0.0", server: nil, requested: nil)
        let offer = P(kind: 2, xid: 42, mac: client, source: peer, address: address, server: server, requested: nil)
        let request = P(kind: 3, xid: 42, mac: client, source: client, address: "0.0.0.0", server: server, requested: address)
        let ack = P(kind: 5, xid: 42, mac: client, source: peer, address: address, server: server, requested: nil)
        let exchange = [discover, offer, request, ack]
        func check(_ trigger: [P], _ final: [P]) throws {
            try CameraDHCPExchange.competition(trigger: trigger, subsequent: final, client: client, address: address, agentMAC: agent)
        }
        try check([discover, offer], exchange)
        for trigger in [[discover], [offer]] {
            #expect(throws: CameraDHCPExchange.Invalid.self) { try check(trigger, exchange) }
        }
        #expect(throws: CameraDHCPExchange.Invalid.self) { try check(exchange, Array(exchange.dropLast())) }
        for kind: UInt8 in [1, 2, 5, 6] {
            let other = P(kind: kind, xid: 87, mac: agent, source: agent, address: address, server: server, requested: nil)
            if kind == 1 {
                try check(exchange, exchange + [other])
            } else {
                #expect(throws: CameraDHCPExchange.Invalid.self) { try check(exchange, exchange + [other]) }
            }
        }
    }

    @Test func requiresOneUnexpiredReservationForThisBootAndClient() throws {
        func check(boot: String = "current", expiry: Int64 = 20, address: String = "10.98.0.50", count: Int = 1, quarantined: Bool = false) throws {
            let entry = CameraDHCPLease.Entry(address: address, mac: client, expiresAfterBootNanos: expiry, quarantined: quarantined)
            let snapshot = CameraDHCPLease.Snapshot(version: 2, bootId: boot, currentBoot: "current", now: 10, matching: Array(repeating: entry, count: count))
            try snapshot.requireLease(for: self.address)
        }
        try check()
        #expect(throws: CameraDHCPExchange.Invalid.self) { try check(boot: "previous") }
        #expect(throws: CameraDHCPExchange.Invalid.self) { try check(expiry: 10) }
        #expect(throws: CameraDHCPExchange.Invalid.self) { try check(expiry: 43_200_000_000_011) }
        #expect(throws: CameraDHCPExchange.Invalid.self) { try check(address: "10.98.0.51") }
        #expect(throws: CameraDHCPExchange.Invalid.self) { try check(count: 0) }
        #expect(throws: CameraDHCPExchange.Invalid.self) { try check(count: 2) }
        #expect(throws: CameraDHCPExchange.Invalid.self) { try check(quarantined: true) }
    }
}
