#if os(Windows)
    import Foundation
    import WinSDK

    package enum PhysicalResourceTarget {
        package struct Invalid: Error, CustomStringConvertible {
            package let description = "Expected a resolved non-loopback physical resource target"
        }

        package static func addresses(_ selector: String) throws -> [String] {
            let host = try hostname(selector)
            var startup = WSADATA()
            guard WSAStartup(WORD(0x0202), &startup) == 0 else { throw invalid }
            defer { _ = WSACleanup() }

            var hints = ADDRINFOW()
            hints.ai_family = Int32(AF_UNSPEC)
            hints.ai_socktype = Int32(SOCK_STREAM)
            var results: UnsafeMutablePointer<ADDRINFOW>?
            let node = Array(host.utf16) + [0]
            let status = node.withUnsafeBufferPointer {
                GetAddrInfoW($0.baseAddress, nil, &hints, &results)
            }
            guard status == 0, let first = results else { throw invalid }
            defer { FreeAddrInfoW(first) }

            var values = Set<String>()
            var item: UnsafeMutablePointer<ADDRINFOW>? = first
            while let current = item {
                let info = current.pointee
                guard let address = info.ai_addr else { throw invalid }
                switch info.ai_family {
                case Int32(AF_INET):
                    guard Int(info.ai_addrlen) >= MemoryLayout<SOCKADDR_IN>.size else {
                        throw invalid
                    }
                    var socketAddress = UnsafeRawPointer(address)
                        .assumingMemoryBound(to: SOCKADDR_IN.self).pointee
                    let numeric = try inetText(
                        family: Int32(AF_INET),
                        address: &socketAddress.sin_addr
                    )
                    guard validIPv4(numeric) else { throw invalid }
                    values.insert(numeric)
                case Int32(AF_INET6):
                    guard Int(info.ai_addrlen) >= MemoryLayout<SOCKADDR_IN6>.size else {
                        throw invalid
                    }
                    var socketAddress = UnsafeRawPointer(address)
                        .assumingMemoryBound(to: SOCKADDR_IN6.self).pointee
                    let numeric =
                        try inetText(
                            family: Int32(AF_INET6),
                            address: &socketAddress.sin6_addr
                        )
                        .split(separator: "%", maxSplits: 1).first.map(String.init) ?? ""
                    if let mapped = mappedIPv4(numeric) {
                        guard validIPv4(mapped) else { throw invalid }
                        values.insert(mapped)
                    } else {
                        guard validIPv6(numeric) else { throw invalid }
                        values.insert(numeric.lowercased())
                    }
                default:
                    throw invalid
                }
                item = info.ai_next
            }
            guard !values.isEmpty else { throw invalid }
            return values.sorted()
        }

        private static func hostname(_ selector: String) throws -> String {
            var host = selector
            if selector.first == "[" {
                guard let close = selector.firstIndex(of: "]") else { throw invalid }
                host = String(selector[selector.index(after: selector.startIndex)..<close])
                let tail = selector[selector.index(after: close)...]
                if !tail.isEmpty {
                    guard tail.first == ":" else { throw invalid }
                    try validatePort(tail.dropFirst())
                }
            } else if selector.filter({ $0 == ":" }).count == 1,
                let colon = selector.firstIndex(of: ":")
            {
                host = String(selector[..<colon])
                try validatePort(selector[selector.index(after: colon)...])
            }
            guard !host.isEmpty, !host.utf8.contains(0),
                host.lowercased().trimmingCharacters(in: CharacterSet(charactersIn: "."))
                    .split(separator: ".").last != "localhost"
            else { throw invalid }
            return host
        }

        private static func validatePort(_ port: Substring) throws {
            guard !port.isEmpty, port.utf8.allSatisfy({ (48...57).contains($0) }),
                let number = UInt16(port), number > 0
            else { throw invalid }
        }

        private static func inetText<T>(family: Int32, address: inout T) throws -> String {
            var buffer = [WCHAR](repeating: 0, count: 64)
            let converted = withUnsafePointer(to: &address) { addressPointer in
                buffer.withUnsafeMutableBufferPointer { output in
                    InetNtopW(
                        family,
                        UnsafeMutableRawPointer(mutating: addressPointer),
                        output.baseAddress,
                        UInt(output.count)
                    )
                }
            }
            guard converted != nil else { throw invalid }
            return String(decoding: buffer.prefix { $0 != 0 }, as: UTF16.self)
        }

        private static func validIPv4(_ value: String) -> Bool {
            let octets = value.split(separator: ".")
            guard octets.count == 4,
                let first = UInt8(octets[0]),
                let bytes = octets.compactMap(UInt8.init), bytes.count == 4
            else { return false }
            return first != 127 && bytes != [0, 0, 0, 0]
        }

        private static func mappedIPv4(_ value: String) -> String? {
            let address = value.lowercased()
            guard address.hasPrefix("::ffff:") else { return nil }
            let suffix = String(address.dropFirst("::ffff:".count))
            if suffix.contains(".") { return suffix }
            let words = suffix.split(separator: ":")
            guard words.count == 2, let high = UInt16(words[0], radix: 16),
                let low = UInt16(words[1], radix: 16)
            else { return nil }
            return [high >> 8, high & 0xff, low >> 8, low & 0xff]
                .map(String.init).joined(separator: ".")
        }

        private static func validIPv6(_ value: String) -> Bool {
            let address = value.lowercased()
            return !address.isEmpty && address != "::" && address != "::1"
        }

        private static var invalid: Invalid { Invalid() }
    }
#endif
