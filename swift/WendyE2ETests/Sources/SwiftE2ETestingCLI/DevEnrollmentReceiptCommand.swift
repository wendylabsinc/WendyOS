import ArgumentParser
import Foundation

#if os(macOS) || os(Linux)
    import CoreFoundation
#endif

/// Reads only the command response and its expected public identity from stdin.
struct DevEnrollmentReceiptCommand: ParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "_dev-enrollment-receipt",
        shouldDisplay: false
    )

    enum Phase: String, ExpressibleByArgument {
        case issued, roster, preflight, retired
    }
    @Argument var phase: Phase

    func run() throws {
        #if os(macOS) || os(Linux)
            do {
                let input = try FileHandle.standardInput.readToEnd() ?? Data()
                let result = try Self.check(phase, input)
                let output = try JSONSerialization.data(
                    withJSONObject: result,
                    options: [.sortedKeys]
                )
                try FileHandle.standardOutput.write(contentsOf: output)
            } catch {
                // Raw service errors and unrelated roster rows do not belong in a public log.
                throw ValidationError("Unexpected Dev enrollment \(phase.rawValue) receipt")
            }
        #else
            throw ValidationError("Dev enrollment receipt verification requires POSIX")
        #endif
    }

    #if os(macOS) || os(Linux)
        static func check(_ phase: Phase, _ bytes: Data) throws -> [String: Any] {
            let input = try CLIFixtureFile.object(bytes, requireUniqueKeys: true)
            let invalid = ValidationError("Unexpected Dev enrollment \(phase.rawValue) receipt")
            guard let tenant = input["tenant"] as? String,
                tenant == "45daaa8d-c04a-44b7-929e-b70aa6c124b9",
                let endpoint = input["endpoint"] as? String, endpoint == "api.dev.wendy.sh:443"
            else { throw invalid }

            func deviceID(_ identity: String) throws -> String {
                let prefix = "spiffe://wendy.sh/tenant/\(tenant)/device/"
                guard identity.hasPrefix(prefix) else { throw invalid }
                let device = String(identity.dropFirst(prefix.count))
                guard validID(device) else { throw invalid }
                return device
            }

            if phase == .issued {
                guard let name = input["name"] as? String, !name.isEmpty,
                    let text = input["response"] as? String
                else { throw invalid }
                let matches = text.matches(
                    of:
                        #/Device enrolled \(name: ([^,\n]+), identity: ([^,\n]+), asset: ([^)\n]+)\)\./#
                )
                guard matches.count == 1, let match = matches.first, match.1 == name else {
                    throw invalid
                }
                let identity = String(match.2)
                let asset = String(match.3)
                guard validID(asset) else { throw invalid }
                return [
                    "principal": identity, "deviceId": try deviceID(identity), "assetId": asset,
                ]
            }

            guard let identity = input["principal"] as? String,
                let asset = input["assetId"] as? String, validID(asset)
            else { throw invalid }
            let device = try deviceID(identity)
            if phase == .roster {
                guard let name = input["name"] as? String, !name.isEmpty,
                    input["deviceId"] as? String == device,
                    let rows = input["response"] as? [[String: Any]]
                else { throw invalid }
                let matches = rows.filter { ($0["name"] as? String) == name }
                guard matches.count == 1, let row = matches.first, row["id"] as? String == asset,
                    row["pkiDeviceName"] as? String == device,
                    let selector = row["selector"] as? String,
                    selector == "cloud://\(endpoint)/tenant/\(tenant)/asset/\(asset)"
                else { throw invalid }
                return ["name": name, "id": asset, "pkiDeviceName": device, "selector": selector]
            }

            guard let row = input["response"] as? [String: Any],
                row["principal"] as? String == identity
            else { throw invalid }
            func flag(_ key: String, is value: Bool) throws -> Bool {
                guard let number = row[key] as? NSNumber,
                    CFGetTypeID(number) == CFBooleanGetTypeID(),
                    number.boolValue == value
                else { throw invalid }
                return value
            }
            if phase == .preflight {
                return [
                    "principal": identity,
                    "cloudBindingVerified": try flag("cloudBindingVerified", is: true),
                    "revocationAttempted": try flag("revocationAttempted", is: false),
                    "assetDeleted": try flag("assetDeleted", is: false),
                    "deviceReset": try flag("deviceReset", is: false),
                ]
            }
            guard row["cloud"] as? String == endpoint, row["assetId"] as? String == asset,
                let fingerprint = input["certificateSHA256"] as? String, !fingerprint.isEmpty,
                let serial = input["certificateSerial"] as? String, !serial.isEmpty,
                row["certificateSHA256"] as? String == fingerprint,
                row["certificateSerial"] as? String == serial
            else { throw invalid }
            return [
                "cloud": endpoint, "principal": identity, "assetId": asset,
                "certificateSHA256": fingerprint, "certificateSerial": serial,
                "certificateRevoked": try flag("certificateRevoked", is: true),
                "assetDeleted": try flag("assetDeleted", is: true),
                "deviceReset": try flag("deviceReset", is: true),
            ]
        }

        private static func validID(_ value: String) -> Bool {
            UUID(uuidString: value)?.uuidString.lowercased() == value
                && value != "00000000-0000-0000-0000-000000000000"
        }
    #endif
}
