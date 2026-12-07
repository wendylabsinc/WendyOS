import Foundation
import Testing

@testable import SwiftE2ETestingCLI

@Suite(.serialized)
struct Go2RawCDRRecorderTests {
    @Test
    func `records the actual manual recorder sample and provenance`() async throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        let payload = Self.sample()
        let output = try fixture.directory("valid")
        let result = try #require(
            try await fixture.invoke([
                Self.call(
                    name: "valid",
                    output: output,
                    payload: payload,
                    receivedNanoseconds: 123_456
                )
            ]).first
        )
        let row = try #require(result["row"] as? [String: Any])

        #expect(result["error"] is NSNull)
        #expect(try Data(contentsOf: output.appendingPathComponent("0000.cdr")) == payload)
        #expect(row["file"] as? String == "0000.cdr")
        #expect(row["bytes"] as? Int == payload.count)
        #expect(row["sha256"] as? String == (try Go2RecordingArchiveContract.sha256(payload)))
        #expect(row["received_monotonic_ns"] as? Int == 123_456)
        #expect(row["firmware_timestamp"] as? Int == 100)
        #expect(row["resolution"] as? Int == 360)
        #expect(row["h264_bytes"] as? Int == 16)
    }

    @Test
    func `rejects invalid raw samples and recording limits without writing`() async throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        let valid = Self.sample()
        var wrongResolution = valid
        wrongResolution.replaceSubrange(12..<16, with: [0xd0, 0x02, 0x00, 0x00])
        let inputs: [(String, Data, [Int])] = [
            ("empty", Data(), []),
            ("oversized", Data(repeating: 0x78, count: 1024 * 1024 + 1), []),
            ("wrong-resolution", wrongResolution, []),
            ("padding", valid + Data("padding-too-long".utf8), []),
            ("sample-limit", valid, Array(repeating: 1, count: 1_800)),
            ("byte-limit", valid, [64 * 1024 * 1024]),
        ]
        var calls: [[String: Any]] = []
        for (name, payload, existingByteLengths) in inputs {
            let output = try fixture.directory(name)
            calls.append(
                Self.call(
                    name: name,
                    output: output,
                    payload: payload,
                    existingByteLengths: existingByteLengths
                )
            )
        }

        let results = try await fixture.invoke(calls)
        #expect(results.count == inputs.count)
        for (result, input) in zip(results, inputs) {
            #expect(result["name"] as? String == input.0)
            #expect(result["error"] as? String == "ValueError")
            #expect(result["row"] is NSNull)
            let output = try #require(
                calls.first { $0["name"] as? String == input.0 }?["output"] as? String
            )
            #expect(try FileManager.default.contentsOfDirectory(atPath: output).isEmpty)
        }
    }

    private static let bridge = #"""
        import base64, importlib.util, json, pathlib, sys
        spec = importlib.util.spec_from_file_location("go2_record_cdr", sys.argv[1])
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)
        results = []
        for call in json.loads(pathlib.Path(sys.argv[2]).read_text()):
            rows = [{"bytes": n} for n in call["existing_byte_lengths"]]
            try:
                module.append_sample(pathlib.Path(call["output"]), base64.b64decode(call["payload_base64"], validate=True), rows, call["received_ns"])
                results.append({"name": call["name"], "error": None, "row": rows[-1]})
            except Exception as error:
                results.append({"name": call["name"], "error": type(error).__name__, "row": None})
        print(json.dumps(results, sort_keys=True))
        """#

    private static func call(
        name: String,
        output: URL,
        payload: Data,
        receivedNanoseconds: Int = 1,
        existingByteLengths: [Int] = []
    ) -> [String: Any] {
        [
            "name": name,
            "output": output.path,
            "payload_base64": payload.base64EncodedString(),
            "received_ns": receivedNanoseconds,
            "existing_byte_lengths": existingByteLengths,
        ]
    }

    private static func sample() -> Data {
        var data = Data([0x00, 0x01, 0x00, 0x01])
        appendLittleEndian(UInt64(100), to: &data)
        appendLittleEndian(UInt32(360), to: &data)
        appendLittleEndian(UInt32(16), to: &data)
        data.append(contentsOf: [0x00, 0x00, 0x00, 0x01, 0x65])
        data.append(Data(repeating: 0x78, count: 11))
        return data
    }

    private static func appendLittleEndian<T: FixedWidthInteger>(_ value: T, to data: inout Data) {
        var value = value.littleEndian
        withUnsafeBytes(of: &value) { data.append(contentsOf: $0) }
    }

    private struct Fixture {
        private let root: URL
        private let repository: URL
        private let request: URL
        private let log: URL

        init() throws {
            root = FileManager.default.temporaryDirectory
                .appendingPathComponent("go2-raw-cdr-\(UUID().uuidString)", isDirectory: true)
            repository = try Self.repositoryRoot(from: URL(fileURLWithPath: #filePath))
            request = root.appendingPathComponent("request.json")
            log = root.appendingPathComponent("python.log")
            try FileManager.default.createDirectory(
                at: root,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
        }

        func directory(_ name: String) throws -> URL {
            let directory = root.appendingPathComponent(name, isDirectory: true)
            try FileManager.default.createDirectory(
                at: directory,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            return directory
        }

        func invoke(_ calls: [[String: Any]]) async throws -> [[String: Any]] {
            try JSONSerialization.data(withJSONObject: calls).write(
                to: request,
                options: .withoutOverwriting
            )
            let recorder = repository.appendingPathComponent(
                ".github/regression-coverage/manual/go2-record-cdr.py"
            )
            let status = try await Go2OwnedCommand.execute(
                command: [
                    "/usr/bin/env", "python3", "-c", Go2RawCDRRecorderTests.bridge,
                    recorder.path, request.path,
                ],
                timeoutSeconds: 30,
                log: log
            )
            guard status == 0 else {
                throw BridgeFailure(
                    status: status,
                    diagnostic: try String(contentsOf: log, encoding: .utf8)
                )
            }
            let data = try Data(contentsOf: log)
            guard let results = try JSONSerialization.jsonObject(with: data) as? [[String: Any]]
            else {
                throw BridgeFailure(status: 0, diagnostic: "recorder returned malformed JSON")
            }
            return results
        }

        func remove() {
            try? FileManager.default.removeItem(at: root)
        }

        private static func repositoryRoot(from source: URL) throws -> URL {
            var candidate = source.standardizedFileURL
            while candidate.pathComponents.count > 1 {
                if FileManager.default.fileExists(
                    atPath: candidate.appendingPathComponent(
                        ".github/regression-coverage/manual/go2-record-cdr.py"
                    ).path
                ) {
                    return candidate
                }
                candidate.deleteLastPathComponent()
            }
            throw BridgeFailure(status: 1, diagnostic: "could not locate the WendyOS checkout")
        }
    }

    private struct BridgeFailure: Error, CustomStringConvertible {
        let status: Int32
        let diagnostic: String

        var description: String {
            "Python recorder bridge exited \(status): \(diagnostic)"
        }
    }
}
