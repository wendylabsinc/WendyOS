import Foundation

struct Go2ReplayAdmission {
    struct Result: Codable, Equatable {
        let kind: String
        let bootID: String?
        let productUUID: String?

        private enum CodingKeys: String, CodingKey {
            case kind
            case bootID = "boot_id"
            case productUUID = "product_uuid"
        }
    }

    struct ProbeResult {
        let exitCode: Int32?
        let stdout: String
        let timedOut: Bool
    }

    enum Failure: Error, LocalizedError {
        case refused(String)
        case timedOut(String)

        var errorDescription: String? {
            switch self {
            case .refused(let message): message
            case .timedOut(let command): "\(command) exceeded its five-second limit"
            }
        }
    }

    private static let acceptedVMKinds: Set<String> = [
        "kvm", "qemu", "vmware", "oracle", "microsoft", "xen", "parallels",
    ]
    private static let uuidPattern =
        "^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$"

    static func admit(
        platform: String,
        effectiveUID: Int,
        environment: [String: String],
        readFile: (String) throws -> String,
        probe: ([String], Int) async throws -> ProbeResult
    ) async throws -> Result {
        guard platform.hasPrefix("linux"), effectiveUID == 0 else {
            throw Failure.refused(
                "requires root inside the reserved disposable Linux VM or hosted runner"
            )
        }

        if environment["GITHUB_ACTIONS"] == "true",
            environment["RUNNER_ENVIRONMENT"] == "github-hosted"
        {
            return Result(kind: "github-hosted", bootID: nil, productUUID: nil)
        }

        let expected = [
            environment["WENDY_GO2_VM_BOOT_ID", default: ""].lowercased(),
            environment["WENDY_GO2_VM_PRODUCT_UUID", default: ""].lowercased(),
        ]
        guard expected.allSatisfy(isUsableUUID), expected[0] != expected[1] else {
            throw Failure.refused(
                "explicit distinct current VM boot_id and product_uuid confirmations are required"
            )
        }

        let actual = [
            try readFile("/proc/sys/kernel/random/boot_id").trimmingCharacters(
                in: .whitespacesAndNewlines
            ).lowercased(),
            try readFile("/sys/class/dmi/id/product_uuid").trimmingCharacters(
                in: .whitespacesAndNewlines
            ).lowercased(),
        ]
        guard actual == expected else {
            throw Failure.refused("confirmed VM identity changed or differs from this host")
        }

        let container = try await probe(["--container"], 5)
        guard !container.timedOut else { throw Failure.timedOut("systemd-detect-virt --container") }
        guard container.exitCode == 1,
            container.stdout.trimmingCharacters(in: .whitespacesAndNewlines) == "none"
        else {
            throw Failure.refused(
                "container, unknown or nested execution is not an operator VM admission"
            )
        }

        let vm = try await probe(["--vm"], 5)
        guard !vm.timedOut else { throw Failure.timedOut("systemd-detect-virt --vm") }
        let kind = vm.stdout.trimmingCharacters(in: .whitespacesAndNewlines)
        guard vm.exitCode == 0, acceptedVMKinds.contains(kind) else {
            throw Failure.refused("this is not a recognized disposable VM")
        }

        return Result(kind: kind, bootID: actual[0], productUUID: actual[1])
    }

    private static func isUsableUUID(_ value: String) -> Bool {
        guard value.range(of: uuidPattern, options: .regularExpression) != nil else { return false }
        let digits = Set(value.filter { $0 != "-" })
        return digits != ["0"] && digits != ["f"]
    }
}
