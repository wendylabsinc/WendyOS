#if os(Linux)
    import Foundation
    import Glibc
    import Testing
    import WendyE2ETesting

    @Suite struct MediaEpisodeGuardTests {
        @Test func lostPhaseReaderReturnsEPIPE() async throws {
            let cli = try await WendyE2ESession.begin(for: .current)
            // Keep the receiver alive after it closes stdin so EPIPE is distinct from process exit.
            let script = #"value=$(dd bs=1 count=1 status=none); exec 0<&-; printf '%s\n' "$value"; exec sleep 10"#
            try await cli.withProcess(executable: "/bin/sh", arguments: ["-c", script], timeoutSeconds: 15) { proc in
                let writer = try await MediaEpisodeFixture.PhaseFeeder(process: proc, identity: MediaEpisodeFixture.identity(proc.pid))
                try await writer.advance(1)
                var output = Data()
                let deadline = ContinuousClock.now + .seconds(3)
                while output.last != 10, let part = try await proc.readStdout(deadline: deadline) { output.append(contentsOf: part) }
                try #require(output == Data("1\n".utf8))
                await #expect(throws: WendyE2ELiveProcessError.systemCall(operation: "write", code: EPIPE)) {
                    try await writer.advance(2)
                }
            }
            try await cli.end()
        }

        @Test func machineOutputPreservesOriginalUTF8Bytes() async throws {
            let dir = FileManager.default.temporaryDirectory.appendingPathComponent(
                UUID().uuidString
            )
            try FileManager.default.createDirectory(
                at: dir,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            defer {
                do { try FileManager.default.removeItem(at: dir) } catch {
                    Issue.record("Control cleanup: \(error)")
                }
            }
            let cli = try await WendyE2ESession.begin(for: .current)
            for valid in [false, true] {
                let input = dir.appendingPathComponent(valid ? "valid" : "invalid")
                let output = dir.appendingPathComponent(input.lastPathComponent + ".stdout")
                var bytes = Data(#"{"episodes":[],"in_progress":[],"detail":""#.utf8)
                bytes.append(contentsOf: valid ? [0xef, 0xbf, 0xbd] : [0xff])
                bytes.append(contentsOf: #""}"#.utf8)
                try bytes.write(to: input, options: .withoutOverwriting)
                let result = try await MediaEpisodeFixture.captureOutput(
                    cli,
                    command: ["/bin/cat", input.path],
                    stdout: output,
                    seconds: 5
                )
                try result.requireSuccess()
                try #require(try Data(contentsOf: output) == bytes)
                if valid {
                    #expect(try MediaJSON.read(output)["detail"] == .string("\u{fffd}"))
                } else {
                    #expect(throws: DecodingError.self) { try MediaJSON.read(output) }
                }
            }
            try await cli.end()
        }

        @Test func rejectsMalformedCLIObjects() throws {
            for malformed in [
                #"{"id":"episode",}"#, #"{"episodes":[],"in_progress":[],}"#,
                #"{"items":["sample",]}"#,
            ] {
                #expect(throws: DecodingError.self) { try MediaJSON.parse(Data(malformed.utf8)) }
            }
            let valid = try MediaJSON.parse(Data(#"{"items":[",]"]}"#.utf8))
            #expect(valid["items"] == .array([.string(",]")]))
        }

        @Test func everyPredictionMustIncludeDetections() throws {
            #expect(throws: MediaEvidenceError.self) {
                try MediaEpisodeFixture.detectionRows(.object([:]))
            }
            #expect(try MediaEpisodeFixture.detectionRows(.object(["detections": .null])).isEmpty)
            #expect(
                try MediaEpisodeFixture.detectionRows(.object(["detections": .array([])])).isEmpty
            )
            #expect(throws: MediaEvidenceError.self) {
                try MediaEpisodeFixture.detectionRows(.object(["detections": .bool(false)]))
            }
        }
    }
#endif
