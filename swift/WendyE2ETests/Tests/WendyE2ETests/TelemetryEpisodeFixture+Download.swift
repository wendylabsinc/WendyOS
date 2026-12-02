import Foundation
import Testing
import WendyE2ETesting

extension TelemetryEpisodeFixture {
    @discardableResult
    func inspect(_ cli: WendyE2ESession, episode: Episode) async throws -> Data {
        let work = URL(fileURLWithPath: try #require(cli.workingDirectory)).appendingPathComponent(
            name
        )
        return try await cli.sh(command("inspect \(episode.id)")) { result in
            try result.requireSuccess()
            let contents = Data(result.stdout.utf8)
            try contents.write(to: work.appendingPathComponent("inspected.json"))
            return contents
        }
    }

    func download(
        _ cli: WendyE2ESession,
        episode: Episode,
        to destination: String,
        includesApplicationRecords: Bool = false
    ) async throws {
        let work = URL(fileURLWithPath: try #require(cli.workingDirectory)).appendingPathComponent(
            name
        )
        let args = "download \(episode.id) --output \(destination)"
        try await cli.sh("cd \(name) && " + command(args)) { result in
            try result.requireSuccess()
            try Data(result.stdout.utf8).write(to: work.appendingPathComponent("download.json"))
        }
        try await verifyDownload(
            cli,
            episode: episode,
            to: destination,
            includesApplicationRecords: includesApplicationRecords
        )
    }

    func verifyDownload(
        _ cli: WendyE2ESession,
        episode: Episode,
        to destination: String,
        includesApplicationRecords: Bool
    ) async throws {
        struct TelemetryManifest: Decodable {
            struct Source: Decodable {
                struct Identity: Decodable { let id: String }
                let source: Identity
                let count: Int
            }
            let sources: [Source]
        }
        struct Sample: Decodable {
            struct Values: Decodable { let memory_total_bytes, uptime_seconds: Double }
            let values: Values
            let episode_nanos: Int64?
        }

        let work = URL(fileURLWithPath: try #require(cli.workingDirectory)).appendingPathComponent(
            name
        )
        let data = try await Self.verifyEnvelope(
            cli,
            work: work,
            episodeID: episode.id,
            name: episode.name,
            destination: destination
        )
        let manifest = try JSONDecoder().decode(TelemetryManifest.self, from: data)
        let root = work.appendingPathComponent(destination)
        let sources = manifest.sources.map(\.source.id).sorted()
        try #require(
            sources == (includesApplicationRecords ? ["applications", "telemetry"] : ["telemetry"])
        )
        let telemetry = try #require(manifest.sources.first { $0.source.id == "telemetry" })
        let bytes = try Data(contentsOf: root.appendingPathComponent("telemetry.jsonl"))
        var lines = bytes.split(separator: 0x0A, omittingEmptySubsequences: false)
        if lines.last?.isEmpty == true { lines.removeLast() }
        try #require(!lines.isEmpty && lines.count == telemetry.count)
        let samples = try lines.map { line in
            _ = try Self.jsonObject(line, in: "telemetry.jsonl")
            return try JSONDecoder().decode(Sample.self, from: line)
        }
        try #require(
            samples.allSatisfy { $0.values.memory_total_bytes > 0 && $0.values.uptime_seconds >= 0 }
        )
        if includesApplicationRecords {
            let timestamps = try samples.map { try #require($0.episode_nanos) }
            try #require(
                timestamps.count >= 2 && zip(timestamps, timestamps.dropFirst()).allSatisfy(<)
            )
        }
    }

    static func verifyEnvelope(
        _ cli: WendyE2ESession,
        work: URL,
        episodeID: String,
        name: String,
        destination: String
    ) async throws -> Data {
        struct Receipt: Decodable {
            let episode, destination: String
            let files: [String]
            let bytes: Int
        }
        struct Manifest: Decodable {
            struct File: Decodable {
                let path, sha256: String
                let size: Int
            }
            let id, name, state: String
            let files: [File]
        }
        try #require(cli.machine.isLocal)
        let root = work.appendingPathComponent(destination)
        let fm = FileManager.default
        var sizes: [String: Int] = [:]
        func inventory(_ directory: URL, prefix: String) throws {
            let attributes = try fm.attributesOfItem(atPath: directory.path)
            try #require(attributes[.type] as? FileAttributeType == .typeDirectory)
            for entry in try fm.contentsOfDirectory(atPath: directory.path) {
                let url = directory.appendingPathComponent(entry)
                let path = prefix + entry
                let attributes = try fm.attributesOfItem(atPath: url.path)
                if attributes[.type] as? FileAttributeType == .typeDirectory {
                    try inventory(url, prefix: path + "/")
                } else {
                    try #require(
                        attributes[.type] as? FileAttributeType == .typeRegular,
                        "Unexpected entry: \(path)"
                    )
                    sizes[path] = try #require(attributes[.size] as? Int)
                }
            }
        }
        try inventory(root, prefix: "")
        let data = try Data(contentsOf: root.appendingPathComponent("manifest.json"))
        let inspected = try Data(contentsOf: work.appendingPathComponent("inspected.json"))
        let actual = try jsonObject(data, in: "manifest.json")
        let expected = try jsonObject(inspected, in: "inspected.json")
        try #require(actual == expected, "Downloaded manifest differs from inspect")
        let manifest = try JSONDecoder().decode(Manifest.self, from: data)
        try #require(
            manifest.id == episodeID && manifest.name == name
                && manifest.state == "complete"
        )

        let receiptData = try Data(contentsOf: work.appendingPathComponent("download.json"))
        _ = try jsonObject(receiptData, in: "download.json")
        let receipt = try JSONDecoder().decode(Receipt.self, from: receiptData)
        try #require(receipt.episode == episodeID && receipt.destination == destination)
        let paths = (manifest.files.map(\.path) + ["manifest.json"]).sorted()
        try #require(paths == receipt.files.sorted() && paths == sizes.keys.sorted())
        try #require(receipt.bytes == sizes.values.reduce(0, +))
        for file in manifest.files {
            try #require(sizes[file.path] == file.size, "Wrong payload size for \(file.path)")
        }
        // Streaming each file keeps binary records out of the command transcript.
        let hashes = manifest.files.map { "sha256sum < " + LocalCLIAssertions.quote($0.path) }
        try await cli.sh(
            "cd " + LocalCLIAssertions.quote(root.path) + " && " + hashes.joined(separator: " && ")
        ) { result in
            try result.requireSuccess()
            let digests = result.stdout.split(separator: "\n").map(String.init)
            try #require(
                digests == manifest.files.map { $0.sha256 + "  -" },
                "Payload checksum mismatch"
            )
        }

        return data
    }

    // The CLI and telemetry writer emit UTF-8. Foundation also accepts wide encodings
    // and trailing commas, and typed decoding alone can skip malformed unknown fields.
    static func jsonObject(_ data: Data, in file: String) throws -> NSDictionary {
        let isUTF8 = !data.contains(0) && String(validating: data, as: UTF8.self) != nil
        func invalid(_ reason: String) -> DecodingError {
            .dataCorrupted(.init(codingPath: [], debugDescription: "\(file): \(reason)"))
        }
        guard isUTF8 else { throw invalid("Expected UTF-8 JSON") }
        var inString = false
        var escaped = false
        var previous: UInt8?
        for byte in data {
            if inString {
                if escaped {
                    escaped = false
                } else if byte == UInt8(ascii: "\\") {
                    escaped = true
                } else if byte == UInt8(ascii: "\"") {
                    inString = false
                }
                continue
            }
            switch byte {
            case 0x20, 0x09, 0x0A, 0x0D: continue
            case UInt8(ascii: "\""): inString = true
            case UInt8(ascii: "]"), UInt8(ascii: "}"):
                guard previous != UInt8(ascii: ",") else { throw invalid("Trailing comma") }
            default: break
            }
            previous = byte
        }
        guard let object = try JSONSerialization.jsonObject(with: data) as? NSDictionary else {
            throw invalid("Expected a JSON object")
        }
        return object
    }
}
