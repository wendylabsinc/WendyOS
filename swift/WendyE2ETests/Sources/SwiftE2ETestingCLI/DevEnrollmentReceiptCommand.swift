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
        case issued, roster, preflight, retired, completed
        case prepareRetirement = "prepare-retirement"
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
            if phase == .prepareRetirement {
                struct Intent: Decodable {
                    let retirementAttempts, retirementInvocations: Int
                    let leafPrincipal: String
                }
                struct Input: Decodable { let response: Intent }
                let intent = try JSONDecoder().decode(Input.self, from: bytes).response
                guard intent.leafPrincipal == identity, (0..<2).contains(intent.retirementAttempts),
                    intent.retirementInvocations == 0,
                    let serial = input["certificateSerial"] as? String, !serial.isEmpty,
                    let fingerprint = input["certificateSHA256"] as? String, !fingerprint.isEmpty
                else { throw invalid }
                return [
                    "retirementAttempts": intent.retirementAttempts + 1,
                    "command": [
                        "device", "unenroll", "--asset-id", asset, "--cloud-grpc", endpoint,
                        "--yes",
                    ],
                ]
            }
            if phase == .completed {
                return try completed(bytes, device: device)
            }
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

        /// Reconcile the command births with the journal only after the owner has finished cleanup.
        private static func completed(_ bytes: Data, device: String) throws -> [String: Any] {
            struct Journal: Decodable {
                let name, cloud, tenant, principal, assetId, deviceId: String
                let enrollmentAttempts, enrollmentInvocations, retirementAttempts,
                    retirementInvocations: Int
                let signedRetirementVerified, verifiedRetired, cloudMayExist: Bool
                let allAgentProcessesReaped, allRuntimeProcessesReaped: Bool
                let privateStateRemoved, privateRuntimeStateRemoved, limitedConfigRemoved: Bool
                let projectedAuthPreserved, noOperatorSecretInAgentState: Bool
                let cleanupFailures: [String]
            }
            struct Call: Decodable {
                let command: [String]
                let directDevice: String?
                let pid: Int32
                let dispatchedAtNs, reapedAtNs: UInt64
                let exit: Int32
                let interrupted, timedOut: Bool
            }
            struct Reset: Decodable {
                let shape: String
                let cloudAssetAbsent, enrollmentKeysRemoved: Bool
            }
            struct Input: Decodable {
                struct Response: Decodable {
                    let journal: Journal
                    let calls: [Call]
                    let reset: Reset
                }
                let endpoint, tenant, name, principal, assetId: String
                let response: Response
            }
            let input = try JSONDecoder().decode(Input.self, from: bytes)
            let journal = input.response.journal
            let reset = input.response.reset
            let invalid = ValidationError("Incomplete Dev enrollment journal")
            guard journal.name == input.name, journal.cloud == input.endpoint,
                journal.tenant == input.tenant,
                journal.principal == input.principal, journal.assetId == input.assetId,
                journal.deviceId == device,
                journal.enrollmentAttempts == 1, journal.enrollmentInvocations == 1,
                (1...2).contains(journal.retirementAttempts), journal.retirementInvocations == 1,
                journal.signedRetirementVerified, journal.verifiedRetired, !journal.cloudMayExist,
                journal.allAgentProcessesReaped, journal.allRuntimeProcessesReaped,
                journal.privateStateRemoved, journal.privateRuntimeStateRemoved,
                journal.limitedConfigRemoved,
                journal.projectedAuthPreserved, journal.noOperatorSecretInAgentState,
                journal.cleanupFailures.isEmpty, reset.shape == "open", reset.cloudAssetAbsent,
                reset.enrollmentKeysRemoved
            else { throw invalid }

            let calls = input.response.calls
            guard
                calls.allSatisfy({
                    $0.pid > 1 && $0.dispatchedAtNs > 0 && $0.reapedAtNs >= $0.dispatchedAtNs
                        && $0.exit == 0 && !$0.interrupted && !$0.timedOut
                })
            else { throw invalid }
            let lifecycle = calls.filter {
                $0.command.starts(with: ["device", "enroll"])
                    || $0.command.starts(with: ["device", "unenroll"])
            }
            guard
                lifecycle.map(\.command) == [
                    ["device", "enroll", "--name", input.name, "--cloud-grpc", input.endpoint],
                    [
                        "device", "unenroll", "--check", "--asset-id", input.assetId,
                        "--cloud-grpc", input.endpoint,
                    ],
                    [
                        "device", "unenroll", "--asset-id", input.assetId, "--cloud-grpc",
                        input.endpoint, "--yes",
                    ],
                ], let address = lifecycle.first?.directDevice, address.hasPrefix("127.0.0.1:"),
                let port = UInt16(address.dropFirst("127.0.0.1:".count)), port > 0,
                lifecycle.allSatisfy({ $0.directDevice == address }),
                zip(lifecycle, lifecycle.dropFirst()).allSatisfy({
                    $0.reapedAtNs <= $1.dispatchedAtNs
                })
            else { throw invalid }
            return [
                "enrollmentInvocations": journal.enrollmentInvocations,
                "retirementInvocations": journal.retirementInvocations, "cliCalls": calls.count,
            ]
        }

        private static func validID(_ value: String) -> Bool {
            UUID(uuidString: value)?.uuidString.lowercased() == value
                && value != "00000000-0000-0000-0000-000000000000"
        }
    #endif
}
