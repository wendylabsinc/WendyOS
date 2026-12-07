import Foundation
import Testing

@testable import SwiftE2ETestingCLI

#if os(Linux) || os(macOS)
    @Suite
    struct Go2RecordingArchiveContractTests {
        @Test
        func `validates copied archive bytes and seals physical acceptance as not run`() throws {
            let fixture = try Fixture()
            defer { fixture.remove() }

            let manifest = try Go2RecordingArchiveContract.validate(
                archive: fixture.archive,
                plan: fixture.plan,
                provenance: fixture.provenance,
                confirmedSerial: fixture.serial
            )

            #expect(manifest.samples.count == 30)
            #expect(manifest.bytes == 750)
            #expect(manifest.robotSerial == fixture.serial)
            #expect(manifest.physicalAcceptance == "not_run")
            #expect(manifest.provenanceSHA256.count == 8)
        }

        @Test
        func `requires an exact operator supplied robot serial`() throws {
            let fixture = try Fixture()
            defer { fixture.remove() }

            #expect(throws: (any Error).self) {
                try Go2RecordingArchiveContract.validate(
                    archive: fixture.archive,
                    plan: fixture.plan,
                    provenance: fixture.provenance,
                    confirmedSerial: "different-robot"
                )
            }
        }

        @Test
        func `rejects changed sample bytes even when original metadata is intact`() throws {
            let fixture = try Fixture()
            defer { fixture.remove() }
            let first = fixture.archive.appendingPathComponent("0000.cdr")
            var bytes = try Data(contentsOf: first)
            bytes[24] ^= 0x01
            try bytes.write(to: first)

            #expect(throws: (any Error).self) {
                try Go2RecordingArchiveContract.validate(
                    archive: fixture.archive,
                    plan: fixture.plan,
                    provenance: fixture.provenance,
                    confirmedSerial: fixture.serial
                )
            }
        }

        @Test(arguments: [
            "hash", "plan", "identity", "receipt", "path", "error", "extra",
            "symlink", "provenance", "serial", "duplicate",
        ])
        func `rejects every original archive admission control`(failure: String) throws {
            let fixture = try Fixture()
            defer { fixture.remove() }

            switch failure {
            case "hash":
                let file = fixture.archive.appendingPathComponent("0000.cdr")
                var bytes = try Data(contentsOf: file)
                bytes[24] ^= 0x01
                try bytes.write(to: file)
            case "plan":
                var bytes = try Data(contentsOf: fixture.plan)
                bytes.append(0x20)
                try bytes.write(to: fixture.plan)
            case "identity":
                try fixture.editReport { report in
                    var robot = try #require(report["robot"] as? [String: Any])
                    robot["serial"] = "another robot"
                    report["robot"] = robot
                }
            case "receipt":
                try fixture.editReport { report in
                    var rows = try #require(report["samples"] as? [[String: Any]])
                    rows[1]["received_monotonic_ns"] = 1
                    report["samples"] = rows
                }
            case "path":
                try fixture.editReport { report in
                    var rows = try #require(report["samples"] as? [[String: Any]])
                    rows[0]["file"] = "../0000.cdr"
                    report["samples"] = rows
                }
            case "error":
                try fixture.editReport { $0["error"] = "interrupted" }
            case "extra":
                try Data("extra".utf8).write(
                    to: fixture.archive.appendingPathComponent("other.cdr")
                )
            case "symlink":
                let file = fixture.archive.appendingPathComponent("0000.cdr")
                let saved = fixture.root.appendingPathComponent("sample-copy")
                try FileManager.default.moveItem(at: file, to: saved)
                try FileManager.default.createSymbolicLink(at: file, withDestinationURL: saved)
            case "provenance":
                try Data("changed".utf8).write(
                    to: fixture.provenance.appendingPathComponent("firmware_record")
                )
            case "serial":
                #expect(throws: (any Error).self) {
                    try Go2RecordingArchiveContract.validate(
                        archive: fixture.archive,
                        plan: fixture.plan,
                        provenance: fixture.provenance,
                        confirmedSerial: "another robot"
                    )
                }
                return
            case "duplicate":
                try Data(#"{"schema_version":1,"schema_version":1}"#.utf8)
                    .write(to: fixture.archive.appendingPathComponent("recording.json"))
            default:
                Issue.record("Unhandled archive fixture: \(failure)")
                return
            }

            #expect(throws: (any Error).self) {
                try Go2RecordingArchiveContract.validate(
                    archive: fixture.archive,
                    plan: fixture.plan,
                    provenance: fixture.provenance,
                    confirmedSerial: fixture.serial
                )
            }
        }

        @Test
        func `rejects duplicate keys in nested input and prepared manifests`() throws {
            let fixture = try Fixture()
            defer { fixture.remove() }
            let duplicate = fixture.root.appendingPathComponent("duplicate.json")
            try Data(#"{"outer":{"identity":"one","identity":"two"}}"#.utf8).write(to: duplicate)

            #expect(throws: (any Error).self) {
                try Go2RecordingArchiveContract.readManifest(duplicate)
            }

            let good = try Go2RecordingArchiveContract.validate(
                archive: fixture.archive,
                plan: fixture.plan,
                provenance: fixture.provenance,
                confirmedSerial: fixture.serial
            )
            let manifestPath = fixture.root.appendingPathComponent("manifest.json")
            try Go2RecordingArchiveContract.writeManifest(good, to: manifestPath)
            var text = try String(contentsOf: manifestPath, encoding: .utf8)
            text = text.replacingOccurrences(
                of: "\n}\n",
                with: ",\n  \"schema_version\": 1\n}\n"
            )
            try Data(text.utf8).write(to: manifestPath)
            #expect(throws: (any Error).self) {
                try Go2RecordingArchiveContract.readManifest(manifestPath)
            }
        }

        @Test
        func `rejects symlinked archive members and unexpected files`() throws {
            let fixture = try Fixture()
            defer { fixture.remove() }
            let first = fixture.archive.appendingPathComponent("0000.cdr")
            let saved = fixture.root.appendingPathComponent("sample-copy")
            try FileManager.default.moveItem(at: first, to: saved)
            try FileManager.default.createSymbolicLink(at: first, withDestinationURL: saved)

            #expect(throws: (any Error).self) {
                try Go2RecordingArchiveContract.validate(
                    archive: fixture.archive,
                    plan: fixture.plan,
                    provenance: fixture.provenance,
                    confirmedSerial: fixture.serial
                )
            }
        }

        @Test
        func `prepares only validated bytes into a new directory`() throws {
            let fixture = try Fixture()
            defer { fixture.remove() }
            let output = fixture.root.appendingPathComponent("prepared", isDirectory: true)

            let original = try Go2RecordingArchiveContract.validate(
                archive: fixture.archive,
                plan: fixture.plan,
                provenance: fixture.provenance,
                confirmedSerial: fixture.serial
            )
            let prepared = try Go2RecordedArchivePrepare.prepare(
                archive: fixture.archive,
                plan: fixture.plan,
                provenance: fixture.provenance,
                output: output,
                confirmedSerial: fixture.serial
            )

            #expect(prepared == original)
            #expect(
                try Go2RecordingArchiveContract.readManifest(
                    output.appendingPathComponent("replay.json")
                ) == original
            )
            #expect(
                try Go2RecordingArchiveContract.validate(
                    archive: output.appendingPathComponent("corpus", isDirectory: true),
                    plan: output.appendingPathComponent("plan.json"),
                    provenance: output.appendingPathComponent("provenance", isDirectory: true),
                    confirmedSerial: fixture.serial
                ) == original
            )
            #expect(throws: (any Error).self) {
                try Go2RecordedArchivePrepare.prepare(
                    archive: fixture.archive,
                    plan: fixture.plan,
                    provenance: fixture.provenance,
                    output: output,
                    confirmedSerial: fixture.serial
                )
            }
        }

        @Test
        func `prepare command validates then seals an exact archive copy`() throws {
            let fixture = try Fixture()
            defer { fixture.remove() }
            let output = fixture.root.appendingPathComponent("command-prepared", isDirectory: true)
            let executable = try Self.cliExecutable()
            let arguments = [
                "go2-recording-archive", "prepare",
                "--archive", fixture.archive.path,
                "--plan", fixture.plan.path,
                "--provenance", fixture.provenance.path,
                "--output", output.path,
                "--confirm-robot-serial", fixture.serial,
            ]

            let prepared = try Self.invoke(executable, arguments: arguments)
            #expect(prepared.status == 0)
            #expect(prepared.stdout.contains("physical acceptance remains not_run"))
            #expect(prepared.stderr.isEmpty)

            let manifest = try Self.invoke(
                executable,
                arguments: [
                    "go2-recording-archive", "manifest", "--path",
                    output.appendingPathComponent("replay.json").path,
                ]
            )
            #expect(manifest.status == 0)
            let manifestObject = try #require(
                JSONSerialization.jsonObject(with: Data(manifest.stdout.utf8)) as? [String: Any]
            )
            #expect(manifestObject["physical_acceptance"] as? String == "not_run")
            #expect((manifestObject["samples"] as? [[String: Any]])?.count == 30)
            #expect(
                try Data(contentsOf: output.appendingPathComponent("corpus/0001.cdr"))
                    == Data(contentsOf: fixture.archive.appendingPathComponent("0001.cdr"))
            )
            #expect(
                try Go2RecordingArchiveContract.validate(
                    archive: output.appendingPathComponent("corpus", isDirectory: true),
                    plan: output.appendingPathComponent("plan.json"),
                    provenance: output.appendingPathComponent("provenance", isDirectory: true),
                    confirmedSerial: fixture.serial
                ).samples.count == 30
            )

            let verified = try Self.invoke(
                executable,
                arguments: [
                    "go2-recording-archive", "verify-prepared",
                    "--archive", output.appendingPathComponent("corpus").path,
                    "--plan", output.appendingPathComponent("plan.json").path,
                    "--provenance", output.appendingPathComponent("provenance").path,
                    "--manifest", output.appendingPathComponent("replay.json").path,
                    "--confirm-robot-serial", fixture.serial,
                ]
            )
            #expect(verified.status == 0)
            let verifiedObject = try #require(
                JSONSerialization.jsonObject(with: Data(verified.stdout.utf8)) as? [String: Any]
            )
            let verifiedManifest = try #require(verifiedObject["manifest"] as? [String: Any])
            let verifiedDigest = try #require(
                verifiedObject["replay_manifest_sha256"] as? String
            )
            #expect(
                verifiedManifest["recording_sha256"] as? String
                    == manifestObject["recording_sha256"] as? String
            )

            let repeatedVerification = try Self.invoke(
                executable,
                arguments: [
                    "go2-recording-archive", "verify-prepared",
                    "--archive", output.appendingPathComponent("corpus").path,
                    "--plan", output.appendingPathComponent("plan.json").path,
                    "--provenance", output.appendingPathComponent("provenance").path,
                    "--manifest", output.appendingPathComponent("replay.json").path,
                    "--confirm-robot-serial", fixture.serial,
                    "--expected-manifest-sha256", verifiedDigest,
                ]
            )
            #expect(repeatedVerification.status == 0)

            let changedManifest = output.appendingPathComponent("replay.json")
            var changedBytes = try Data(contentsOf: changedManifest)
            changedBytes.append(0x20)
            try changedBytes.write(to: changedManifest)
            let changedVerification = try Self.invoke(
                executable,
                arguments: [
                    "go2-recording-archive", "verify-prepared",
                    "--archive", output.appendingPathComponent("corpus").path,
                    "--plan", output.appendingPathComponent("plan.json").path,
                    "--provenance", output.appendingPathComponent("provenance").path,
                    "--manifest", changedManifest.path,
                    "--confirm-robot-serial", fixture.serial,
                    "--expected-manifest-sha256", verifiedDigest,
                ]
            )
            #expect(changedVerification.status != 0)

            let repeated = try Self.invoke(executable, arguments: arguments)
            #expect(repeated.status != 0)
        }

        private struct Fixture {
            let root = FileManager.default.temporaryDirectory
                .appendingPathComponent("go2-recording-\(UUID().uuidString)", isDirectory: true)
            var archive: URL { root.appendingPathComponent("archive", isDirectory: true) }
            var provenance: URL { root.appendingPathComponent("provenance", isDirectory: true) }
            var plan: URL { root.appendingPathComponent("plan.json") }
            let serial = "GO2-SERIAL-TEST-1"

            init() throws {
                try FileManager.default.createDirectory(
                    at: archive,
                    withIntermediateDirectories: true
                )
                try FileManager.default.createDirectory(
                    at: provenance,
                    withIntermediateDirectories: true
                )
                let cameraList = Data(#"[{"stable_id":"ros2:front-camera","id":128}]"#.utf8)
                var evidence: [String: Data] = ["camera_list": cameraList]
                for name in Go2RecordingArchiveContract.provenanceNames where evidence[name] == nil
                {
                    evidence[name] = Data("fixture-\(name)".utf8)
                }
                var recordDescriptors: [String: [String: String]] = [:]
                for (name, bytes) in evidence {
                    try bytes.write(to: provenance.appendingPathComponent(name))
                    recordDescriptors[name] = [
                        "sha256": try Go2RecordingArchiveContract.sha256(bytes)
                    ]
                }

                let robot: [String: Any] = [
                    "model": "Unitree Go2", "serial": serial, "firmware": "1.2.3",
                    "firmware_record": "firmware_record", "wired_interface": "eth0",
                    "topic": "/frontvideostream", "resolution": 360,
                ]
                let target: [String: Any] = [
                    "selector": "fixture", "serial": "target-serial", "owner": "owner",
                    "board": "board", "kernel": "kernel", "camera_stable_id": "ros2:front-camera",
                    "node": "/dev/video128",
                ]
                let descriptors = recordDescriptors.filter { $0.key != "firmware_record" }
                let planObject: [String: Any] = [
                    "schema_version": 1, "robot": robot, "target": target,
                    "source_commit": String(repeating: "a", count: 40),
                    "nonce": "go2-camera-0123456789ab",
                    "cli": ["sha256": String(repeating: "b", count: 64)],
                    "agent": ["sha256": String(repeating: "c", count: 64)],
                    "firmware_record": recordDescriptors["firmware_record"]!,
                    "records": descriptors,
                ]
                let planBytes = try JSONSerialization.data(
                    withJSONObject: planObject,
                    options: [.sortedKeys]
                )
                try planBytes.write(to: plan)

                var rows: [[String: Any]] = []
                for index in 0..<30 {
                    let timestamp = UInt64(index + 1)
                    let sample = Self.sample(timestamp: timestamp)
                    let name = String(format: "%04d.cdr", index)
                    try sample.write(to: archive.appendingPathComponent(name))
                    rows.append([
                        "file": name,
                        "sha256": try Go2RecordingArchiveContract.sha256(sample),
                        "bytes": sample.count,
                        "received_monotonic_ns": UInt64(1_000_000_000 + index * 50_000_000),
                        "firmware_timestamp": timestamp,
                        "resolution": 360,
                        "h264_bytes": 5,
                    ])
                }
                let recording: [String: Any] = [
                    "schema_version": 1, "error": NSNull(),
                    "plan_sha256": try Go2RecordingArchiveContract.sha256(planBytes),
                    "robot": robot, "target": target,
                    "acceptance": "not_run", "physical_identity": "operator confirmation required",
                    "samples": rows,
                ]
                let report = try JSONSerialization.data(
                    withJSONObject: recording,
                    options: [.sortedKeys]
                )
                try report.write(to: archive.appendingPathComponent("recording.json"))
            }

            func remove() {
                try? FileManager.default.removeItem(at: root)
            }

            func editReport(_ edit: (inout [String: Any]) throws -> Void) throws {
                let url = archive.appendingPathComponent("recording.json")
                var report =
                    try JSONSerialization.jsonObject(with: Data(contentsOf: url))
                    as! [String: Any]
                try edit(&report)
                try JSONSerialization.data(withJSONObject: report, options: [.sortedKeys])
                    .write(to: url)
            }

            private static func sample(timestamp: UInt64) -> Data {
                var bytes: [UInt8] = [0, 1, 0, 0]
                bytes += (0..<8).map { UInt8((timestamp >> (8 * $0)) & 0xff) }
                bytes += [0x68, 0x01, 0, 0]  // resolution 360, little endian
                bytes += [5, 0, 0, 0]
                bytes += [0, 0, 0, 1, 0x65]
                return Data(bytes)
            }
        }

        private struct ProcessResult {
            let status: Int32
            let stdout: String
            let stderr: String
        }

        private static func cliExecutable() throws -> URL {
            let repositoryRoot = URL(fileURLWithPath: #filePath)
                .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
                .deletingLastPathComponent().deletingLastPathComponent()
            let packageRoot = repositoryRoot.appendingPathComponent("swift/WendyE2ETests")
            let candidates = [
                packageRoot.appendingPathComponent(".build/out/Products/Debug/swift-e2e-testing"),
                packageRoot.appendingPathComponent(".build/debug/swift-e2e-testing"),
            ]
            if let candidate = candidates.first(where: {
                FileManager.default.isExecutableFile(atPath: $0.path)
            }) {
                return candidate
            }
            throw NSError(
                domain: "Go2RecordingArchiveContractTests",
                code: 1,
                userInfo: [
                    NSLocalizedDescriptionKey: "Swift E2E CLI product was not built"
                ]
            )
        }

        private static func invoke(_ executable: URL, arguments: [String]) throws -> ProcessResult {
            let process = Process()
            let stdout = Pipe()
            let stderr = Pipe()
            process.executableURL = executable
            process.arguments = arguments
            process.standardInput = FileHandle.nullDevice
            process.standardOutput = stdout
            process.standardError = stderr
            try process.run()
            let output = stdout.fileHandleForReading.readDataToEndOfFile()
            let errors = stderr.fileHandleForReading.readDataToEndOfFile()
            process.waitUntilExit()
            return ProcessResult(
                status: process.terminationStatus,
                stdout: String(decoding: output, as: UTF8.self),
                stderr: String(decoding: errors, as: UTF8.self)
            )
        }
    }
#endif
