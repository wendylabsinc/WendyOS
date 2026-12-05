package import Foundation

/// Foundation accepts trailing commas. Check the original bytes before using a JSON decoder.
package enum FixtureJSONSyntax {
    package enum Problem { case encoding, controlByte, trailingComma }
    package static func problem(in data: Data) -> Problem? {
        guard !data.contains(0), String(validating: data, as: UTF8.self) != nil else {
            return .encoding
        }
        var quoted = false
        var escaped = false
        var last: UInt8?
        for byte in data {
            if quoted {
                if byte < 0x20 { return .controlByte }
                if escaped {
                    escaped = false
                } else if byte == 0x5c {
                    escaped = true
                } else if byte == 0x22 {
                    quoted = false
                }
            } else {
                switch byte {
                case 9, 10, 13, 32: continue
                case 0x22: quoted = true
                case 0x5d, 0x7d:
                    if last == 0x2c { return .trailingComma }
                default: break
                }
                last = byte
            }
        }
        return nil
    }
}
