import ArgumentParser

#if os(macOS)
    import Darwin
#elseif os(Linux)
    import Glibc
#endif

/// Bind the detached Agent and HTTP endpoint to the operator-selected LAN host.
struct HTTPAppAddressCommand: ParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "_http-app-address",
        shouldDisplay: false
    )

    private struct LookupError: Error, CustomStringConvertible {
        let description: String
        init(_ description: String) { self.description = description }
    }

    @Argument var target: String
    @Argument var agent: String
    @Argument var http: String

    func run() throws {
        #if os(macOS) || os(Linux)
            let address = try Self.commonAddress(
                target: Self.addresses(target),
                agent: Self.addresses(agent),
                http: Self.addresses(http)
            )
            print(address)
        #else
            throw LookupError("Native LAN address verification requires a POSIX CLI host")
        #endif
    }

    static func commonAddress(
        target: Set<String>,
        agent: Set<String>,
        http: Set<String>
    ) throws -> String {
        guard agent.isSubset(of: target), http.isSubset(of: target),
            let address = agent.intersection(http).min()
        else {
            throw LookupError("detached device or HTTP host differs from selected LAN target")
        }
        return address
    }

    #if os(macOS) || os(Linux)
        private static func addresses(_ host: String) throws -> Set<String> {
            var hints = addrinfo()
            hints.ai_family = AF_INET
            #if os(macOS)
                hints.ai_socktype = SOCK_STREAM
            #else
                hints.ai_socktype = Int32(SOCK_STREAM.rawValue)
            #endif
            var rows: UnsafeMutablePointer<addrinfo>?
            let status = getaddrinfo(host, nil, &hints, &rows)
            guard status == 0, let first = rows else {
                throw LookupError(
                    "IPv4 lookup failed for \(host): \(String(cString: gai_strerror(status)))"
                )
            }
            defer { freeaddrinfo(first) }
            var result: Set<String> = []
            var next: UnsafeMutablePointer<addrinfo>? = first
            while let row = next {
                let info = row.pointee
                var buffer = [CChar](repeating: 0, count: Int(INET_ADDRSTRLEN))
                guard info.ai_family == AF_INET, let address = info.ai_addr,
                    getnameinfo(
                        address,
                        info.ai_addrlen,
                        &buffer,
                        socklen_t(buffer.count),
                        nil,
                        0,
                        NI_NUMERICHOST
                    ) == 0
                else { throw LookupError("Invalid IPv4 answer for \(host)") }
                result.insert(
                    String(
                        decoding: buffer.prefix { $0 != 0 }.map { UInt8(bitPattern: $0) },
                        as: UTF8.self
                    )
                )
                next = info.ai_next
            }
            return result
        }
    #endif
}
