package import Foundation

package enum WendyFixtureJSON {
    package enum Failure: Error {
        case invalidEncodingOrSyntax, invalidObject, repeatedMembers
    }

    package static func object(
        _ bytes: Data, requireUniqueKeys: Bool = false
    ) throws -> [String: Any] {
        let invalid = Failure.invalidEncodingOrSyntax
        guard String(validating: bytes, as: UTF8.self) != nil, !bytes.contains(0),
            !bytes.starts(with: [0xef, 0xbb, 0xbf])
        else { throw invalid }
        // Foundation accepts trailing commas. The CLI writes strict JSON.
        var memberCount = 0
        var quoted = false
        var escaped = false
        var previous: UInt8?
        for byte in bytes {
            if quoted {
                if escaped {
                    escaped = false
                } else if byte == UInt8(ascii: "\\") {
                    escaped = true
                } else if byte == UInt8(ascii: "\"") {
                    quoted = false
                }
            } else {
                switch byte {
                case 0x09, 0x0A, 0x0D, 0x20: continue
                case UInt8(ascii: "\""): quoted = true
                case UInt8(ascii: ":"): memberCount += 1
                case UInt8(ascii: "]"), UInt8(ascii: "}"):
                    if previous == UInt8(ascii: ",") { throw invalid }
                default: break
                }
                previous = byte
            }
        }
        guard let object = (try? JSONSerialization.jsonObject(with: bytes)) as? [String: Any]
        else {
            throw Failure.invalidObject
        }
        // A dictionary decoder can collapse repeated members in the original document.
        if requireUniqueKeys && memberCount != decodedMemberCount(object) {
            throw Failure.repeatedMembers
        }
        return object
    }

    private static func decodedMemberCount(_ value: Any) -> Int {
        if let object = value as? [String: Any] {
            return object.values.reduce(object.count) { $0 + decodedMemberCount($1) }
        }
        if let array = value as? [Any] {
            return array.reduce(0) { $0 + decodedMemberCount($1) }
        }
        return 0
    }
}
