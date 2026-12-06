import Foundation

/// Preserve Python json.loads rejection of malformed trailing commas on both
/// Foundation implementations before interpreting actual CLI fields.
enum AuthModesJSON {
    enum Failure: Error { case invalidJSON }
    // Quoted comma/brace text remains valid; only structural commas before
    // a closing delimiter are refused before Foundation interprets the value.
    static func object(_ text: String) throws -> Any {
        let data = Data(text.utf8)
        var inString = false
        var escaped = false
        var previous: UInt8?
        for byte in data {
            if inString {
                if escaped {
                    escaped = false
                } else if byte == 92 {
                    escaped = true
                } else if byte == 34 {
                    inString = false
                }
                continue
            }
            switch byte {
            case 32, 9, 10, 13: continue
            case 34: inString = true
            case 93, 125:
                if previous == 44 { throw Failure.invalidJSON }
            default: break
            }
            previous = byte
        }
        return try JSONSerialization.jsonObject(with: data, options: [.fragmentsAllowed])
    }
}
