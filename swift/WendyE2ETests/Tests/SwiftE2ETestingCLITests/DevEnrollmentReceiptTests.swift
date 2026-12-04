#if os(macOS) || os(Linux)
    import Foundation
    import Testing

    @testable import SwiftE2ETestingCLI

    struct DevEnrollmentReceiptTests {
        private let tenant = "45daaa8d-c04a-44b7-929e-b70aa6c124b9"
        private let endpoint = "api.dev.wendy.sh:443"
        private let name = "e2e-synthetic"
        private let asset = "11111111-2222-4333-8444-555555555555"
        private let device = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
        private var principal: String { "spiffe://wendy.sh/tenant/\(tenant)/device/\(device)" }
        private var selector: String { "cloud://\(endpoint)/tenant/\(tenant)/asset/\(asset)" }
        private var row: [String: String] {
            ["name": name, "id": asset, "pkiDeviceName": device, "selector": selector]
        }

        private func check(
            _ phase: DevEnrollmentReceiptCommand.Phase,
            _ response: Any
        ) throws -> [String: Any] {
            let input: [String: Any] = [
                "name": name, "tenant": tenant, "endpoint": endpoint, "principal": principal,
                "deviceId": device, "assetId": asset,
                "certificateSerial": "123", "certificateSHA256": String(repeating: "a", count: 64),
                "response": response,
            ]
            return try DevEnrollmentReceiptCommand.check(
                phase,
                JSONSerialization.data(withJSONObject: input)
            )
        }

        @Test func issuedIdentityComesFromOneNormalCLIResult() throws {
            let line = "Device enrolled (name: \(name), identity: \(principal), asset: \(asset))."
            let output = "Enrolling \(name) with PKI...\n" + line + "\n"
            let actual = try check(.issued, output)
            #expect(
                actual as? [String: String] == [
                    "principal": principal, "assetId": asset, "deviceId": device,
                ]
            )
            for bad in [
                output + line, line.replacingOccurrences(of: name, with: "other"),
                line.replacingOccurrences(of: "/device/", with: "/operator/"),
                line.replacingOccurrences(of: tenant, with: asset),
                line.replacingOccurrences(of: device, with: device.uppercased()),
                line.replacingOccurrences(of: asset, with: "00000000-0000-0000-0000-000000000000"),
            ] {
                #expect(throws: (any Error).self) { try check(.issued, bad) }
            }
        }

        @Test func selectsTheExactAssetAndNeverReturnsANeighborsFields() throws {
            var unrelated = row
            unrelated["name"] = "other"
            var extra = row
            extra["unrelatedPublicDetail"] = "other metadata"
            let actual = try check(.roster, [unrelated, extra])
            #expect(actual as? [String: String] == row)
            for bad in [
                [], [row, row], [unrelated], [row.merging(["id": device]) { $1 }],
                [row.merging(["pkiDeviceName": asset]) { $1 }],
                [
                    row.merging([
                        "selector": selector.replacingOccurrences(of: tenant, with: device)
                    ]) { $1 }
                ],
            ] {
                #expect(throws: (any Error).self) { try check(.roster, bad) }
            }
        }

        @Test func readOnlyPreflightAndSignedRetirementRequireTheirOwnBooleanClaims() throws {
            let preflight: [String: Any] = [
                "principal": principal, "cloudBindingVerified": true,
                "revocationAttempted": false, "assetDeleted": false, "deviceReset": false,
            ]
            let retirement: [String: Any] = [
                "principal": principal, "cloud": endpoint, "assetId": asset,
                "certificateSerial": "123", "certificateSHA256": String(repeating: "a", count: 64),
                "certificateRevoked": true, "assetDeleted": true, "deviceReset": true,
            ]
            _ = try check(.preflight, preflight)
            _ = try check(.retired, retirement)
            for (phase, response) in [
                (DevEnrollmentReceiptCommand.Phase.preflight, preflight), (.retired, retirement),
            ] {
                for key in response.keys {
                    var changed = response
                    changed.removeValue(forKey: key)
                    #expect(throws: (any Error).self) { try check(phase, changed) }
                    changed[key] = response[key] is String ? "unrelated" as Any : NSNumber(value: 1)
                    #expect(throws: (any Error).self) { try check(phase, changed) }
                }
            }
        }

        @Test func preparesOnlyAnUndispatchedRetirementForTheIssuedLeaf() throws {
            let first: [String: Any] = [
                "leafPrincipal": principal, "retirementInvocations": 0, "retirementAttempts": 0,
            ]
            for previous in [0, 1] {
                let intent = try check(
                    .prepareRetirement,
                    first.merging(["retirementAttempts": previous]) { $1 }
                )
                #expect(intent["retirementAttempts"] as? Int == previous + 1)
                #expect(
                    intent["command"] as? [String] == [
                        "device", "unenroll", "--asset-id", asset, "--cloud-grpc", endpoint,
                        "--yes",
                    ]
                )
            }
            for invalid: [String: Any] in [
                ["retirementInvocations": 1], ["retirementAttempts": 2], ["retirementAttempts": -1],
                ["retirementInvocations": false],
                ["leafPrincipal": principal.replacingOccurrences(of: device, with: asset)],
            ] {
                #expect(throws: (any Error).self) {
                    try check(.prepareRetirement, first.merging(invalid) { $1 })
                }
            }
        }

        @Test func receiptsMustShowOneActualRetirementAndCompletedPrivateCleanup() throws {
            var journal: [String: Any] = [
                "name": name, "cloud": endpoint, "tenant": tenant, "principal": principal,
                "assetId": asset, "deviceId": device, "cloudMayExist": false,
                "cleanupFailures": [String](),
                "enrollmentAttempts": 1, "enrollmentInvocations": 1, "retirementAttempts": 1,
                "retirementInvocations": 1,
            ]
            for key in [
                "verifiedRetired", "signedRetirementVerified", "allAgentProcessesReaped",
                "allRuntimeProcessesReaped", "limitedConfigRemoved", "privateStateRemoved",
                "privateRuntimeStateRemoved", "projectedAuthPreserved",
                "noOperatorSecretInAgentState",
            ] {
                journal[key] = true
            }
            let commands = [
                ["device", "enroll", "--name", name, "--cloud-grpc", endpoint],
                ["device", "unenroll", "--check", "--asset-id", asset, "--cloud-grpc", endpoint],
                ["device", "unenroll", "--asset-id", asset, "--cloud-grpc", endpoint, "--yes"],
            ]
            let calls: [[String: Any]] = commands.enumerated().map { index, command in
                [
                    "command": command, "directDevice": "127.0.0.1:1234", "pid": 300 + index,
                    "dispatchedAtNs": 10 + index * 2, "reapedAtNs": 11 + index * 2,
                    "exit": 0, "timedOut": false, "interrupted": false,
                ]
            }
            let reset: [String: Any] = [
                "shape": "open", "cloudAssetAbsent": true, "enrollmentKeysRemoved": true,
            ]
            let input: [String: Any] = ["journal": journal, "calls": calls, "reset": reset]
            let result = try check(.completed, input)
            #expect(result["retirementInvocations"] as? Int == 1)
            for difference: [String: Any] in [
                ["calls": calls + [calls[2]]], ["calls": [calls[0], calls[2]]],
                ["journal": journal.merging(["limitedConfigRemoved": false]) { $1 }],
                ["journal": journal.merging(["cleanupFailures": ["unreaped"]]) { $1 }],
                ["reset": reset.merging(["cloudAssetAbsent": false]) { $1 }],
            ] {
                #expect(throws: (any Error).self) {
                    try check(.completed, input.merging(difference) { $1 })
                }
            }
        }

        @Test func duplicateResponseKeysCannotCollapseIntoAValidReceipt() throws {
            let input: [String: Any] = [
                "name": name, "tenant": tenant, "endpoint": endpoint, "principal": principal,
                "deviceId": device, "assetId": asset, "response": [row],
            ]
            let bytes = try JSONSerialization.data(
                withJSONObject: input,
                options: [.sortedKeys, .withoutEscapingSlashes]
            )
            _ = try DevEnrollmentReceiptCommand.check(.roster, bytes)
            let json = String(decoding: bytes, as: UTF8.self)
            let repeated = json.replacingOccurrences(
                of: #""id":"#,
                with: #""id":"ffffffff-ffff-4fff-8fff-ffffffffffff","id":"#
            )
            try #require(repeated != json)
            #expect(throws: (any Error).self) {
                try DevEnrollmentReceiptCommand.check(.roster, Data(repeated.utf8))
            }
        }
    }
#endif
