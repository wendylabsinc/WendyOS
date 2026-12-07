import CoreFoundation
import Foundation

#if canImport(Crypto)
    import Crypto
#endif

#if os(Linux)
    import Glibc
#elseif os(macOS)
    import Darwin
#endif

struct Go2RecordingArchiveContract {
    static let maximumArchiveBytes = 64 * 1024 * 1024
    static let maximumDocumentBytes = 2 * 1024 * 1024
    static let provenanceNames = [
        "firmware_record", "device_info", "installed_agent", "camera_list",
        "kernel_module", "ros_interfaces", "baseline_apps", "recovery",
    ]

    struct Sample: Codable, Equatable {
        let file: String
        let sha256: String
        let receivedMonotonicNS: UInt64
        let bytes: Int

        private enum CodingKeys: String, CodingKey {
            case file
            case sha256
            case receivedMonotonicNS = "received_monotonic_ns"
            case bytes
        }
    }

    struct Manifest: Codable, Equatable {
        let schemaVersion: Int
        let recordingSHA256: String
        let planSHA256: String
        let robotSerial: String
        let firmware: String
        let sourceCommit: String
        let provenanceSHA256: [String: String]
        let samples: [Sample]
        let bytes: Int
        let physicalAcceptance: String
        let scope: String

        private enum CodingKeys: String, CodingKey {
            case schemaVersion = "schema_version"
            case recordingSHA256 = "recording_sha256"
            case planSHA256 = "plan_sha256"
            case robotSerial = "robot_serial"
            case firmware
            case sourceCommit = "source_commit"
            case provenanceSHA256 = "provenance_sha256"
            case samples
            case bytes
            case physicalAcceptance = "physical_acceptance"
            case scope
        }
    }

    enum Failure: Error, CustomStringConvertible {
        case invalid(String)

        var description: String {
            switch self {
            case .invalid(let message): message
            }
        }
    }

    static func validate(
        archive: URL,
        plan: URL,
        provenance: URL,
        confirmedSerial: String
    ) throws -> Manifest {
        try requireDirectory(archive, message: "archive must be a real directory")
        try requireDirectory(provenance, message: "provenance must be a real directory")
        let (planBytes, planObject) = try document(plan, maximum: maximumDocumentBytes)
        let (recordingBytes, report) = try document(
            archive.appendingPathComponent("recording.json"),
            maximum: maximumDocumentBytes
        )

        try require(
            integer(planObject["schema_version"]) == 1
                && integer(report["schema_version"]) == 1,
            "unsupported recording schema"
        )
        try require(
            report.keys.contains("error") && report["error"] is NSNull,
            "recording did not complete successfully"
        )
        let planSHA = try sha256(planBytes)
        try require(string(report["plan_sha256"]) == planSHA, "recording plan checksum mismatch")
        try require(
            equalJSON(report["robot"], planObject["robot"])
                && equalJSON(report["target"], planObject["target"]),
            "recording identity differs from sealed plan"
        )
        try require(
            string(report["acceptance"]) == "not_run"
                && string(report["physical_identity"]) == "operator confirmation required",
            "recording report changes the recorder acceptance contract"
        )

        guard let robot = planObject["robot"] as? [String: Any],
            let target = planObject["target"] as? [String: Any],
            let records = planObject["records"] as? [String: Any]
        else { throw Failure.invalid("plan identity/records must be objects") }
        try identity(
            robot,
            fields: ["model", "serial", "firmware", "firmware_record", "wired_interface"]
        )
        try identity(
            target,
            fields: ["selector", "serial", "owner", "board", "kernel", "camera_stable_id", "node"]
        )
        try require(
            string(robot["serial"]) == confirmedSerial,
            "exact robot serial confirmation required"
        )
        try require(
            string(robot["model"]) == "Unitree Go2"
                && string(robot["topic"]) == "/frontvideostream"
                && integer(robot["resolution"]) == 360,
            "not the observed Go2 front 360p format"
        )
        let stableID = try requiredString(
            target["camera_stable_id"],
            "invalid observed ROS camera identity"
        )
        let node = try requiredString(target["node"], "invalid observed ROS camera identity")
        try require(
            stableID.hasPrefix("ros2:")
                && node.range(
                    of: #"^/dev/video1(?:2[89]|[3-9][0-9])$"#,
                    options: .regularExpression
                ) != nil,
            "invalid observed ROS camera identity"
        )
        let sourceCommit = try requiredString(
            planObject["source_commit"],
            "source commit must be pinned"
        )
        try require(
            sourceCommit.range(of: #"^[a-f0-9]{40}$"#, options: .regularExpression) != nil,
            "source commit must be pinned"
        )
        try require(
            string(planObject["nonce"])?.range(
                of: #"^go2-camera-[a-f0-9]{12}$"#,
                options: .regularExpression
            ) != nil,
            "invalid capture nonce"
        )
        for key in ["cli", "agent"] {
            try require(
                string((planObject[key] as? [String: Any])?["sha256"])?.range(
                    of: #"^[a-f0-9]{64}$"#,
                    options: .regularExpression
                ) != nil,
                "missing pinned binary hash"
            )
        }

        var provenanceHashes: [String: String] = [:]
        for name in provenanceNames {
            let descriptorValue = name == "firmware_record" ? planObject[name] : records[name]
            guard let descriptor = descriptorValue as? [String: Any] else {
                throw Failure.invalid("missing provenance descriptor: \(name)")
            }
            let bytes = try regular(
                provenance.appendingPathComponent(name),
                maximum: 16 * 1024 * 1024
            )
            let digest = try sha256(bytes)
            try require(
                string(descriptor["sha256"]) == digest,
                "provenance checksum mismatch: \(name)"
            )
            provenanceHashes[name] = digest
        }

        let cameraData = try regular(
            provenance.appendingPathComponent("camera_list"),
            maximum: 16 * 1024 * 1024
        )
        let cameraRows = try json(cameraData) as? [[String: Any]] ?? []
        let matches = cameraRows.filter { string($0["stable_id"]) == stableID }
        guard matches.count == 1,
            integer(matches[0]["id"]).map({ node == "/dev/video\($0)" }) == true
        else {
            throw Failure.invalid("observed camera inventory mismatch")
        }

        guard let rows = report["samples"] as? [[String: Any]], (30...1800).contains(rows.count)
        else {
            throw Failure.invalid("recording must contain 30 through 1800 samples")
        }
        var total = 0
        var previous: UInt64 = 0
        var samples: [Sample] = []
        for (index, row) in rows.enumerated() {
            guard let count = integer(row["bytes"]),
                let receipt = unsigned(row["received_monotonic_ns"]),
                let timestamp = unsigned(row["firmware_timestamp"]),
                let resolution = integer(row["resolution"]),
                let payloadLength = integer(row["h264_bytes"])
            else { throw Failure.invalid("sample metadata must contain exact integers") }
            let name = String(format: "%04d.cdr", index)
            try require(string(row["file"]) == name, "recording sample order/name mismatch")
            let raw = try regular(archive.appendingPathComponent(name), maximum: 1024 * 1024)
            total += raw.count
            try require(total <= maximumArchiveBytes, "recording exceeds 64 MiB")
            let digest = try sha256(raw)
            try require(
                count == raw.count && string(row["sha256"]) == digest,
                "sample checksum/size mismatch: \(name)"
            )
            try require(
                receipt > previous && receipt > 0,
                "recording receipts must strictly advance"
            )
            previous = receipt
            try require(
                raw.count >= 24 && raw[0] == 0 && raw[1] == 1,
                "invalid CDR encapsulation: \(name)"
            )
            let sampleTimestamp = raw.readUInt64LE(at: 4)
            let sampleResolution = raw.readUInt32LE(at: 12)
            let sampleLength = raw.readUInt32LE(at: 16)
            try require(
                sampleResolution == 360 && sampleLength >= 5
                    && Int(sampleLength) <= raw.count - 20
                    && raw.count - 20 - Int(sampleLength) <= 3,
                "invalid CDR geometry/length: \(name)"
            )
            try require(
                sampleTimestamp == timestamp && Int(sampleResolution) == resolution
                    && Int(sampleLength) == payloadLength,
                "sample metadata differs from bytes: \(name)"
            )
            let payload = raw.subdata(in: 20..<(20 + Int(sampleLength)))
            try require(
                payload.starts(with: [0, 0, 1]) || payload.starts(with: [0, 0, 0, 1]),
                "not Annex-B H264: \(name)"
            )
            samples.append(
                Sample(file: name, sha256: digest, receivedMonotonicNS: receipt, bytes: raw.count)
            )
        }

        let expectedMembers = Set(["recording.json"] + samples.map(\.file))
        let actualMembers = Set(try FileManager.default.contentsOfDirectory(atPath: archive.path))
        try require(actualMembers == expectedMembers, "unexpected archive members")
        let elapsed =
            Double(samples.last!.receivedMonotonicNS - samples.first!.receivedMonotonicNS) / 1e9
        try require(
            (1...35).contains(elapsed),
            "recording receipt interval outside bounded physical capture"
        )

        return Manifest(
            schemaVersion: 1,
            recordingSHA256: try sha256(recordingBytes),
            planSHA256: planSHA,
            robotSerial: confirmedSerial,
            firmware: try requiredString(robot["firmware"], "missing identity: firmware"),
            sourceCommit: sourceCommit,
            provenanceSHA256: provenanceHashes,
            samples: samples,
            bytes: total,
            physicalAcceptance: "not_run",
            scope: "archived bytes; identity and physical challenge still require human review"
        )
    }

    static func writeManifest(_ manifest: Manifest, to url: URL) throws {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
        var data = try encoder.encode(manifest)
        data.append(0x0a)
        try data.write(to: url, options: .atomic)
    }

    static func createNewOutputDirectory(_ url: URL) throws {
        #if os(Linux) || os(macOS)
            guard mkdir(url.path, 0o700) == 0 else {
                throw Failure.invalid("output must be a new directory: \(url.path)")
            }
        #else
            throw Failure.invalid("archived Go2 replay requires a POSIX host")
        #endif
    }

    static func readManifest(_ url: URL) throws -> Manifest {
        let bytes = try regular(url, maximum: maximumDocumentBytes)
        try rejectDuplicateKeys(bytes)
        let decoder = JSONDecoder()
        return try decoder.decode(Manifest.self, from: bytes)
    }

    static func verifyPreparedReplay(
        archive: URL,
        plan: URL,
        provenance: URL,
        replayManifest: URL,
        confirmedSerial: String,
        expectedManifestSHA256: String?
    ) throws -> (manifest: Manifest, manifestSHA256: String) {
        let manifest = try validate(
            archive: archive,
            plan: plan,
            provenance: provenance,
            confirmedSerial: confirmedSerial
        )
        guard try readManifest(replayManifest) == manifest else {
            throw Failure.invalid("prepared replay manifest changed")
        }
        let bytes = try regular(replayManifest, maximum: maximumDocumentBytes)
        let digest = try sha256(bytes)
        if let expectedManifestSHA256, expectedManifestSHA256 != digest {
            throw Failure.invalid("replay manifest changed after admission")
        }
        return (manifest, digest)
    }

    static func sha256(_ data: Data) throws -> String {
        #if canImport(Crypto)
            return SHA256.hash(data: data).map { String(format: "%02x", $0) }.joined()
        #else
            throw Failure.invalid("Swift Crypto is unavailable on this host")
        #endif
    }

    private static func document(_ url: URL, maximum: Int) throws -> (Data, [String: Any]) {
        let bytes = try regular(url, maximum: maximum)
        let value = try json(bytes)
        guard let object = value as? [String: Any] else {
            throw Failure.invalid("expected a JSON object in \(url.lastPathComponent)")
        }
        return (bytes, object)
    }

    private static func json(_ data: Data) throws -> Any {
        try rejectDuplicateKeys(data)
        return try JSONSerialization.jsonObject(with: data, options: [.fragmentsAllowed])
    }

    private static func regular(_ url: URL, maximum: Int) throws -> Data {
        #if os(Linux) || os(macOS)
            var info = stat()
            guard lstat(url.path, &info) == 0, (info.st_mode & S_IFMT) == S_IFREG,
                info.st_size > 0, info.st_size <= maximum
            else { throw Failure.invalid("need bounded regular non-symlink file: \(url.path)") }
            return try Data(contentsOf: url, options: [.mappedIfSafe])
        #else
            throw Failure.invalid("archived Go2 replay requires a POSIX host")
        #endif
    }

    private static func requireDirectory(_ url: URL, message: String) throws {
        #if os(Linux) || os(macOS)
            var info = stat()
            guard lstat(url.path, &info) == 0, (info.st_mode & S_IFMT) == S_IFDIR else {
                throw Failure.invalid(message)
            }
        #else
            throw Failure.invalid("archived Go2 replay requires a POSIX host")
        #endif
    }

    private static func identity(_ object: [String: Any], fields: [String]) throws {
        for key in fields {
            _ = try requiredString(object[key], "missing identity: \(key)")
        }
    }

    private static func requiredString(_ value: Any?, _ message: String) throws -> String {
        guard let value = value as? String,
            !value.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty,
            !value.unicodeScalars.contains(where: { $0.value < 32 })
        else { throw Failure.invalid(message) }
        return value
    }

    private static func string(_ value: Any?) -> String? { value as? String }
    private static func integer(_ value: Any?) -> Int? {
        guard let number = value as? NSNumber, CFGetTypeID(number) != CFBooleanGetTypeID() else {
            return nil
        }
        return Int(number.stringValue)
    }
    private static func unsigned(_ value: Any?) -> UInt64? {
        guard let number = value as? NSNumber, CFGetTypeID(number) != CFBooleanGetTypeID() else {
            return nil
        }
        return UInt64(number.stringValue)
    }
    private static func equalJSON(_ lhs: Any?, _ rhs: Any?) -> Bool {
        guard let lhs, let rhs,
            let left = try? JSONSerialization.data(
                withJSONObject: lhs,
                options: [.sortedKeys, .fragmentsAllowed]
            ),
            let right = try? JSONSerialization.data(
                withJSONObject: rhs,
                options: [.sortedKeys, .fragmentsAllowed]
            )
        else { return false }
        return left == right
    }
    private static func require(_ condition: @autoclosure () -> Bool, _ message: String) throws {
        guard condition() else { throw Failure.invalid(message) }
    }

    private static func rejectDuplicateKeys(_ data: Data) throws {
        var parser = DuplicateKeyScanner(bytes: Array(data))
        try parser.scan()
    }

    private struct DuplicateKeyScanner {
        let bytes: [UInt8]
        var index = 0

        mutating func scan() throws {
            skipWhitespace()
            try value()
            skipWhitespace()
            guard index == bytes.count else { throw Failure.invalid("invalid JSON trailing bytes") }
        }

        mutating func value() throws {
            skipWhitespace()
            guard index < bytes.count else { throw Failure.invalid("invalid JSON") }
            switch bytes[index] {
            case 0x7b: try object()
            case 0x5b: try array()
            case 0x22: _ = try string()
            case 0x74: try literal("true")
            case 0x66: try literal("false")
            case 0x6e: try literal("null")
            default: try number()
            }
        }

        mutating func object() throws {
            index += 1
            skipWhitespace()
            if take(0x7d) { return }
            var keys = Set<String>()
            while true {
                skipWhitespace()
                let key = try string()
                guard keys.insert(key).inserted else {
                    throw Failure.invalid("duplicate JSON key: \(key)")
                }
                skipWhitespace()
                guard take(0x3a) else { throw Failure.invalid("invalid JSON object") }
                try value()
                skipWhitespace()
                if take(0x7d) { return }
                guard take(0x2c) else { throw Failure.invalid("invalid JSON object") }
            }
        }

        mutating func array() throws {
            index += 1
            skipWhitespace()
            if take(0x5d) { return }
            while true {
                try value()
                skipWhitespace()
                if take(0x5d) { return }
                guard take(0x2c) else { throw Failure.invalid("invalid JSON array") }
            }
        }

        mutating func string() throws -> String {
            let start = index
            guard take(0x22) else { throw Failure.invalid("invalid JSON string") }
            var escaped = false
            while index < bytes.count {
                let byte = bytes[index]
                index += 1
                if escaped {
                    escaped = false
                    continue
                }
                if byte == 0x5c {
                    escaped = true
                    continue
                }
                if byte == 0x22 {
                    let fragment = Data(bytes[start..<index])
                    guard
                        let result = try JSONSerialization.jsonObject(
                            with: fragment,
                            options: [.fragmentsAllowed]
                        ) as? String
                    else {
                        throw Failure.invalid("invalid JSON string")
                    }
                    return result
                }
            }
            throw Failure.invalid("unterminated JSON string")
        }

        mutating func literal(_ expected: String) throws {
            let literal = Array(expected.utf8)
            guard bytes[index...].starts(with: literal) else {
                throw Failure.invalid("invalid JSON literal")
            }
            index += literal.count
        }

        mutating func number() throws {
            let start = index
            while index < bytes.count
                && ![0x2c, 0x5d, 0x7d, 0x20, 0x09, 0x0a, 0x0d].contains(bytes[index])
            { index += 1 }
            guard start < index, let text = String(bytes: bytes[start..<index], encoding: .utf8),
                Double(text) != nil
            else {
                throw Failure.invalid("invalid JSON number")
            }
        }

        mutating func skipWhitespace() {
            while index < bytes.count && [0x20, 0x09, 0x0a, 0x0d].contains(bytes[index]) {
                index += 1
            }
        }

        mutating func take(_ byte: UInt8) -> Bool {
            guard index < bytes.count, bytes[index] == byte else { return false }
            index += 1
            return true
        }
    }
}

extension Data {
    fileprivate func readUInt32LE(at offset: Int) -> UInt32 {
        (0..<4).reduce(UInt32(0)) { $0 | (UInt32(self[offset + $1]) << (8 * $1)) }
    }
    fileprivate func readUInt64LE(at offset: Int) -> UInt64 {
        (0..<8).reduce(UInt64(0)) { $0 | (UInt64(self[offset + $1]) << (8 * $1)) }
    }
}
