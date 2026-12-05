import Foundation
import Testing

#if os(macOS) || os(Linux)
    struct CameraDHCPStatusTests {
        @Test(arguments: ["disabled", "waiting", "serving", "blocked"])
        func distinguishesMissingAndMalformedStateFlags(_ state: String) throws {
            let flags = ["enabled": state != "disabled", "serving": state == "serving"]
            for (field, expected) in flags {
                var row: [String: Any] = [
                    "interface_name": "camera0", "present": true, "carrier": true, "up": true,
                    "state": state, "detail": state,
                ]
                row.merge(flags) { _, flag in flag }
                func decode() throws -> String {
                    let data = try JSONSerialization.data(withJSONObject: ["interfaces": [row]])
                    return try CameraDHCPLifecycle.interface(from: data, expecting: state).state
                }
                #expect(try decode() == state)
                row[field] = nil
                if expected {
                    #expect(throws: CameraDHCPExchange.Invalid.self) { try decode() }
                } else {
                    #expect(try decode() == state)
                }
                row[field] = NSNull()
                #expect(throws: DecodingError.self) { try decode() }
                row[field] = !expected
                #expect(throws: CameraDHCPExchange.Invalid.self) { try decode() }
            }
        }
    }
#endif
