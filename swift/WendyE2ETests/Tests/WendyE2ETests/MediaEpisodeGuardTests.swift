#if os(Linux)
    import Foundation
    import Glibc
    import Testing
    import WendyE2ETesting

    @Suite struct MediaEpisodeGuardTests {
        @Test func lostPhaseReaderReturnsEPIPE() throws {
            let path = FileManager.default.temporaryDirectory.appendingPathComponent(
                UUID().uuidString
            ).path
            try #require(mkfifo(path, 0o600) == 0)
            defer { #expect(unlink(path) == 0) }
            let reader = open(path, O_RDONLY | O_NONBLOCK | O_CLOEXEC)
            try #require(reader >= 0)
            let fd = open(path, O_WRONLY | O_NONBLOCK | O_CLOEXEC)
            guard fd >= 0 else {
                close(reader)
                throw POSIXError(.EIO)
            }
            let file = FileHandle(fileDescriptor: fd, closeOnDealloc: true)
            defer { try? file.close() }
            let writer = MediaEpisodeFixture.PhaseFeeder(
                pipe: file,
                identity: try MediaEpisodeFixture.identity(getpid())
            )
            try writer.advance(1)
            var byte: UInt8 = 0
            let count = read(reader, &byte, 1)
            let closed = close(reader)
            try #require(count == 1 && byte == UInt8(ascii: "1") && closed == 0)
            #expect(throws: POSIXError(.EPIPE)) { try writer.advance(2) }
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
