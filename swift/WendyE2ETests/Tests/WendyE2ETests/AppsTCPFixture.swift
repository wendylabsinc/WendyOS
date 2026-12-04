import Foundation
import WendyE2ETesting

#if canImport(Darwin)
    import Darwin
#elseif canImport(Glibc)
    import Glibc
#endif

/// Passive TCP acceptability, not device identity. Existing signed identity checks
/// still precede Cloud writes. Normal OS resolver/netcat commands have native owned
/// deadlines so DNS cannot leave a blocked Swift task or an unowned child behind.
enum AppsTCPFixture {
    enum Failure: Error, Equatable {
        case unsupportedSession, invalidInput, unavailableTools, resolutionFailed,
            probeFailed, deadline, occupied, waitExpired
    }

    static func requireUnusedPort(_ cli: WendyE2ESession, host: String, port: Int) async throws {
        let open = try await probe(cli, host: host, port: port, connectSeconds: 2, ipv4Only: true)
        guard !open else { throw Failure.occupied }
    }

    static func probe(
        _ cli: WendyE2ESession,
        host: String,
        port: Int,
        connectSeconds: Int = 1,
        ipv4Only: Bool = false,
        deadline: ContinuousClock.Instant = .now.advanced(by: .seconds(180))
    ) async throws -> Bool {
        guard cli.machine.isLocal, (1...65535).contains(port), (1...180).contains(connectSeconds),
            !host.isEmpty, !host.utf8.contains(0)
        else { throw Failure.invalidInput }
        let tools = try tools()
        guard FileManager.default.isExecutableFile(atPath: tools.nc) else {
            throw Failure.unavailableTools
        }
        let resolved = try await resolve(cli, host: host, ipv4Only: ipv4Only, deadline: deadline)
        // Match AF_INET connect_ex for the unused-port check; recovery's
        // create_connection equivalent tries all available address families.
        let addresses = ipv4Only ? Array(resolved.prefix(1)) : resolved
        for address in addresses {
            var args = ["-z", "-n", family(address) == .v4 ? "-4" : "-6"]
            #if os(macOS)
                args += ["-G", String(connectSeconds)]
            #endif
            args += ["-w", String(connectSeconds), "--", address, String(port)]
            let result = try await run(
                cli,
                executable: tools.nc,
                arguments: args,
                deadline: deadline
            )
            if result.status.exitCode == 0 { return true }
            // A normal refused/unavailable connection is netcat's exit 1. Tool,
            // signal, native deadline and resolver failures remain setup errors.
            guard result.status.exitCode == 1 else { throw Failure.probeFailed }
        }
        return false
    }

    static func wait(
        _ cli: WendyE2ESession,
        host: String,
        port: Int,
        open: Bool,
        seconds: Int
    ) async throws {
        guard (1...180).contains(seconds) else { throw Failure.invalidInput }
        let start = ContinuousClock.now
        let until = start.advanced(by: .seconds(seconds))
        let hardDeadline = start.advanced(by: .seconds(180))
        repeat {
            let current: Bool
            do {
                current = try await probe(cli, host: host, port: port, deadline: hardDeadline)
            } catch Failure.resolutionFailed {
                // Match the former recovery observer's socket OSError -> closed
                // mapping; the unused-port preflight still rejects DNS errors.
                current = false
            }
            if current == open {
                struct Receipt: Encodable {
                    let utc: String
                    let host: String
                    let port: Int
                    let open: Bool
                }
                let receipt = Receipt(
                    utc: ISO8601DateFormatter().string(from: Date()),
                    host: host,
                    port: port,
                    open: current
                )
                print(String(decoding: try JSONEncoder().encode(receipt), as: UTF8.self))
                return
            }
            guard ContinuousClock.now < until else { throw Failure.waitExpired }
            try await Task.sleep(for: .milliseconds(250))
        } while true
    }

    private static func resolve(
        _ cli: WendyE2ESession,
        host: String,
        ipv4Only: Bool,
        deadline: ContinuousClock.Instant
    ) async throws -> [String] {
        if let version = family(host) {
            guard !ipv4Only || version == .v4 else { throw Failure.resolutionFailed }
            return [host]
        }
        let config = try tools()
        guard FileManager.default.isExecutableFile(atPath: config.resolver) else {
            throw Failure.unavailableTools
        }
        let result = try await run(
            cli,
            executable: config.resolver,
            arguments: config.arguments + [host],
            deadline: deadline
        )
        #if os(Linux)
            if result.status.exitCode == 2 { throw Failure.resolutionFailed }
        #endif
        guard result.status.isSuccess else { throw Failure.probeFailed }
        var addresses: [String] = []
        for line in result.stdout.split(whereSeparator: \.isNewline) {
            #if os(macOS)
                let fields = line.split(whereSeparator: \.isWhitespace)
                guard fields.count == 2, fields[0] == "ip_address:" || fields[0] == "ipv6_address:"
                else { continue }
                let address = String(fields[1])
            #else
                guard let first = line.split(whereSeparator: \.isWhitespace).first else { continue }
                let address = String(first)
            #endif
            if let version = family(address), !ipv4Only || version == .v4,
                !addresses.contains(address)
            {
                addresses.append(address)
            }
        }
        guard !addresses.isEmpty else { throw Failure.resolutionFailed }
        return addresses
    }

    private static func tools() throws -> (nc: String, resolver: String, arguments: [String]) {
        #if os(macOS)
            return ("/usr/bin/nc", "/usr/bin/dscacheutil", ["-q", "host", "-a", "name"])
        #elseif os(Linux)
            return ("/usr/bin/nc.openbsd", "/usr/bin/getent", ["ahosts"])
        #else
            throw Failure.unsupportedSession
        #endif
    }

    private enum Family: Equatable { case v4, v6 }

    private static func family(_ address: String) -> Family? {
        #if os(macOS) || os(Linux)
            var ipv4 = in_addr()
            if inet_pton(AF_INET, address, &ipv4) == 1 { return .v4 }
            var ipv6 = in6_addr()
            let literal = String(address.split(separator: "%", maxSplits: 1).first ?? "")
            if inet_pton(AF_INET6, literal, &ipv6) == 1 { return .v6 }
        #endif
        return nil
    }

    private static func run(
        _ cli: WendyE2ESession,
        executable: String,
        arguments: [String],
        deadline: ContinuousClock.Instant
    ) async throws -> WendyE2EShellResult {
        let remaining = ContinuousClock.now.duration(to: deadline)
        guard remaining > .zero else { throw Failure.deadline }
        let parts = remaining.components
        let seconds = min(180, max(1, Int(parts.seconds) + (parts.attoseconds > 0 ? 1 : 0)))
        let result = try await cli.run(
            executable: executable,
            arguments: arguments,
            timeoutSeconds: seconds
        )
        guard !result.timedOut else { throw Failure.deadline }
        return result
    }
}
