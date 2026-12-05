#if os(macOS) || os(Linux)
    import Foundation
    #if os(macOS)
        import Darwin
    #else
        import Glibc
    #endif

    /// Resolve on the CLI machine and reject the entire selection if *any* answer is local.
    package enum PhysicalResourceTarget {
        package struct Invalid: Error, CustomStringConvertible {
            package let description = "Expected a resolved non-loopback physical resource target"
        }
        package static func addresses(_ selector: String) throws -> [String] {
            let host: Substring
            var port: Substring?
            if selector.first == "[" {
                guard let close = selector.firstIndex(of: "]") else { throw invalid }
                host = selector[selector.index(after: selector.startIndex)..<close]
                let tail = selector[selector.index(after: close)...]
                if !tail.isEmpty {
                    guard tail.first == ":" else { throw invalid }
                    port = tail.dropFirst()
                }
            } else if selector.filter({ $0 == ":" }).count == 1,
                let split = selector.firstIndex(of: ":")
            {
                host = selector[..<split]
                port = selector[selector.index(after: split)...]
            } else {
                host = selector[...]
            }
            if let port {
                guard !port.isEmpty, port.utf8.allSatisfy({ (48...57).contains($0) }),
                    let number = UInt16(port), number > 0
                else { throw invalid }
            }
            guard !host.isEmpty, !host.utf8.contains(0),
                host.lowercased().split(separator: ".").last != "localhost"
            else { throw invalid }
            var hints = addrinfo()
            hints.ai_family = AF_UNSPEC
            #if os(Linux)
                hints.ai_socktype = Int32(SOCK_STREAM.rawValue)
            #else
                hints.ai_socktype = SOCK_STREAM
            #endif
            var rows: UnsafeMutablePointer<addrinfo>?
            guard getaddrinfo(String(host), nil, &hints, &rows) == 0, let first = rows else {
                throw invalid
            }
            defer { freeaddrinfo(first) }
            var ips = Set<String>()
            var row: UnsafeMutablePointer<addrinfo>? = first
            while let current = row {
                let info = current.pointee
                guard let address = info.ai_addr else { throw invalid }
                switch info.ai_family {
                case AF_INET:
                    guard Int(info.ai_addrlen) >= MemoryLayout<sockaddr_in>.size else {
                        throw invalid
                    }
                    var ip = UnsafeRawPointer(address).load(as: sockaddr_in.self).sin_addr
                    ips.insert(try withUnsafeBytes(of: &ip) { try numeric(Array($0)) })
                case AF_INET6:
                    guard Int(info.ai_addrlen) >= MemoryLayout<sockaddr_in6>.size else {
                        throw invalid
                    }
                    var ip = UnsafeRawPointer(address).load(as: sockaddr_in6.self).sin6_addr
                    ips.insert(try withUnsafeBytes(of: &ip) { try numeric(Array($0)) })
                default: throw invalid
                }
                row = info.ai_next
            }
            guard !ips.isEmpty else { throw invalid }
            return ips.sorted()
        }

        static func numeric(_ bytes: [UInt8]) throws -> String {
            if bytes.count == 16 && bytes.starts(with: Array(repeating: 0, count: 10) + [255, 255])
            {
                return try numeric(Array(bytes.suffix(4)))
            }
            guard bytes.contains(where: { $0 != 0 }) else { throw invalid }
            if bytes.count == 4 {
                guard bytes[0] != 127 else { throw invalid }
                return bytes.map(String.init).joined(separator: ".")
            }
            guard bytes.count == 16, bytes != Array(repeating: 0, count: 15) + [1] else {
                throw invalid
            }
            // Python ipaddress serializes IPv4-compatible (unmapped) IPv6 as hex.
            if bytes.prefix(12).allSatisfy({ $0 == 0 }) {
                let high = UInt16(bytes[12]) << 8 | UInt16(bytes[13])
                let low = UInt16(bytes[14]) << 8 | UInt16(bytes[15])
                return "::" + (high == 0 ? "" : String(high, radix: 16) + ":")
                    + String(low, radix: 16)
            }
            var buffer = [CChar](repeating: 0, count: Int(INET6_ADDRSTRLEN))
            guard inet_ntop(AF_INET6, bytes, &buffer, socklen_t(buffer.count)) != nil else {
                throw invalid
            }
            return String(
                decoding: buffer.prefix { $0 != 0 }.map { UInt8(bitPattern: $0) },
                as: UTF8.self
            )
        }

        private static var invalid: Invalid {
            Invalid()
        }
    }
#endif
