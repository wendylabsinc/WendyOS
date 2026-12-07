#if os(Windows)
    import Foundation
    @preconcurrency import WinSDK

    package enum PhysicalResourceTarget {
        package struct Invalid: Error, CustomStringConvertible {
            package let description = "Expected a resolved non-loopback physical resource target"
        }

        package static func addresses(_ selector: String) throws -> [String] {
            let host = try hostName(from: selector)
            var startup = WSADATA()
            guard WSAStartup(0x0202, &startup) == 0 else { throw Invalid() }
            defer { _ = WSACleanup() }

            var hints = ADDRINFOW()
            hints.ai_family = 0
            hints.ai_socktype = SOCK_STREAM
            var result: UnsafeMutablePointer<ADDRINFOW>?
            let status = host.withCString(encodedAs: UTF16.self) { node in
                GetAddrInfoW(node, nil, &hints, &result)
            }
            guard status == 0, let first = result else { throw Invalid() }
            defer { FreeAddrInfoW(first) }

            var ipv4: [[UInt8]] = []
            var ipv6: [[UInt8]] = []
            var row: UnsafeMutablePointer<ADDRINFOW>? = first
            while let current = row {
                let info = current.pointee
                guard let address = info.ai_addr else { throw Invalid() }
                if info.ai_family == AF_INET {
                    guard Int(info.ai_addrlen) >= MemoryLayout<SOCKADDR_IN>.size else {
                        throw Invalid()
                    }
                    let socketAddress = address.withMemoryRebound(
                        to: SOCKADDR_IN.self,
                        capacity: 1
                    ) { $0.pointee }
                    ipv4.append(withUnsafeBytes(of: socketAddress.sin_addr) { Array($0) })
                } else if info.ai_family == AF_INET6 {
                    guard Int(info.ai_addrlen) >= MemoryLayout<SOCKADDR_IN6>.size else {
                        throw Invalid()
                    }
                    let socketAddress = address.withMemoryRebound(
                        to: SOCKADDR_IN6.self,
                        capacity: 1
                    ) { $0.pointee }
                    ipv6.append(withUnsafeBytes(of: socketAddress.sin6_addr) { Array($0) })
                } else {
                    throw Invalid()
                }
                row = info.ai_next
            }
            return try addresses(ipv4: ipv4, ipv6: ipv6)
        }

        package static func addresses(ipv4: [[UInt8]], ipv6: [[UInt8]]) throws -> [String] {
            var values = Set<String>()
            for bytes in ipv4 {
                try requirePhysicalIPv4(bytes)
                values.insert(self.ipv4(bytes))
            }
            for bytes in ipv6 {
                if bytes.count == 16,
                    bytes.starts(with: Array(repeating: 0, count: 10) + [255, 255])
                {
                    let mapped = Array(bytes.suffix(4))
                    try requirePhysicalIPv4(mapped)
                    values.insert(self.ipv4(mapped))
                } else {
                    try requirePhysicalIPv6(bytes)
                    values.insert(self.ipv6(bytes))
                }
            }
            guard !values.isEmpty else { throw Invalid() }
            return values.sorted()
        }

        private static func hostName(from selector: String) throws -> String {
            let host: Substring
            var port: Substring?
            if selector.first == "[" {
                guard let close = selector.firstIndex(of: "]") else { throw Invalid() }
                host = selector[selector.index(after: selector.startIndex)..<close]
                let tail = selector[selector.index(after: close)...]
                if !tail.isEmpty {
                    guard tail.first == ":" else { throw Invalid() }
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
                else { throw Invalid() }
            }
            guard !host.isEmpty, !host.utf8.contains(0),
                host.lowercased().trimmingCharacters(in: CharacterSet(charactersIn: "."))
                    .split(separator: ".").last != "localhost"
            else { throw Invalid() }
            return String(host)
        }

        private static func requirePhysicalIPv4(_ bytes: [UInt8]) throws {
            guard bytes.count == 4, bytes[0] != 127, bytes.contains(where: { $0 != 0 }) else {
                throw Invalid()
            }
        }

        private static func requirePhysicalIPv6(_ bytes: [UInt8]) throws {
            guard bytes.count == 16, bytes.contains(where: { $0 != 0 }),
                bytes != Array(repeating: 0, count: 15) + [1]
            else { throw Invalid() }
        }

        private static func ipv4(_ bytes: [UInt8]) -> String {
            bytes.map(String.init).joined(separator: ".")
        }

        private static func ipv6(_ bytes: [UInt8]) -> String {
            let words = stride(from: 0, to: 16, by: 2).map {
                UInt16(bytes[$0]) << 8 | UInt16(bytes[$0 + 1])
            }
            let best = words.indices.reduce(into: (start: 0, count: 0)) { best, index in
                guard words[index] == 0 else { return }
                var end = index
                while end < words.count && words[end] == 0 { end += 1 }
                let count = end - index
                if count >= 2 && count > best.count { best = (index, count) }
            }
            guard best.count > 0 else {
                return words.map { String($0, radix: 16) }.joined(separator: ":")
            }
            let left = words[..<best.start].map { String($0, radix: 16) }.joined(separator: ":")
            let right = words[(best.start + best.count)...].map { String($0, radix: 16) }
                .joined(separator: ":")
            return left + "::" + right
        }
    }
#endif
