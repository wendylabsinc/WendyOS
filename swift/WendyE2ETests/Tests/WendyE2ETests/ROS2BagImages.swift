import Foundation

/// Cross-check Humble's lossless Image samples against the camera's live exposures.
enum ROS2BagImages {
    struct Invalid: Error, CustomStringConvertible {
        let description: String
        init(_ text: String) { description = text }
    }

    struct Receipt: Codable, Equatable {
        let topic: String
        let samples: [[Int64]]
        let viewed: [[Int64]]
    }

    private struct Topics: Decodable { let topics: [[String]] }
    private struct End: Decodable { let count: Int }
    private struct Image: Decodable {
        let topic, frameID, encoding: String
        let width, height, step, endian: UInt32
        let seconds: Int32
        let nanoseconds: UInt32
        let arrival: Int64
        let plane: Data
    }

    private static func requirePixels(_ plane: Data, exposure: ROS2Exposure) throws {
        let word = (2 << 18) | (exposure.phase << 16) | exposure.sequence
        var expected = Data(capacity: ROS2Exposure.size)
        for band in 0..<4 {
            var row = Data(capacity: 320)
            for column in 0..<5 {
                let shift = 19 - (band * 5 + column)
                row.append(Data(repeating: (word >> shift) & 1 == 1 ? 224 : 32, count: 64))
            }
            for _ in 0..<60 { expected.append(row) }
        }
        guard plane == expected else { throw Invalid("Corrupt recorded image pixels") }
    }

    static func receipt(readerOutput: Data, camera: String, viewed: [[Int64]]) throws -> Receipt {
        // Humble's storage plugin also emits diagnostics. Its peer emits one JSON
        // record per line, bounded by the topic inventory and final message count.
        let lines = readerOutput.split(separator: 10).filter { $0.first == 123 }
        guard lines.count >= 2, let first = lines.first, let last = lines.last else {
            throw Invalid("Incomplete Humble reader output")
        }
        let decoder = JSONDecoder()
        let topic = "/" + camera + "/image_raw"
        guard try decoder.decode(Topics.self, from: first).topics == [[topic, "sensor_msgs/msg/Image", "cdr"]] else {
            throw Invalid("Unexpected recorded topic or serialization")
        }
        let messages = lines.dropFirst().dropLast()
        guard try decoder.decode(End.self, from: last).count == messages.count else {
            throw Invalid("Incomplete Humble message sequence")
        }
        var samples: [[Int64]] = []
        var epoch: Int64?
        var prior = (arrival: Int64(0), stamp: Int64(0), sequence: Int64(0), phase: Int64(0))
        for line in messages {
            let frame = try decoder.decode(Image.self, from: line)
            guard frame.topic == topic, frame.frameID == camera, frame.width == 320, frame.height == 240,
                  frame.step == 320, frame.encoding == "mono8", frame.endian == 0 else {
                throw Invalid("Foreign or incorrectly encoded ROS Image")
            }
            let exposure = try ROS2Exposure(frame.plane)
            try requirePixels(frame.plane, exposure: exposure)
            let seq = Int64(exposure.sequence), phase = Int64(exposure.phase)
            guard frame.nanoseconds < 1_000_000_000 else { throw Invalid("Invalid source nanoseconds") }
            let stamp = Int64(frame.seconds) * 1_000_000_000 + Int64(frame.nanoseconds)
            let origin = stamp - seq * 125_000_000
            guard origin > 0, origin.isMultiple(of: 1_000_000_000), epoch == nil || epoch == origin,
                  frame.arrival > prior.arrival, stamp > prior.stamp, seq > prior.sequence, phase >= prior.phase else {
                throw Invalid("Recorded source clock, arrival or exposure order changed")
            }
            epoch = origin
            prior = (frame.arrival, stamp, seq, phase)
            samples.append([phase, seq, stamp, frame.arrival])
        }
        guard viewed.count == 3, viewed.enumerated().allSatisfy({ index, pair in
            pair.count == 2 && pair[0] == Int64(index) && samples.contains { $0.starts(with: pair) }
        }) else { throw Invalid("Live exposure missing from the downloaded bag") }
        return Receipt(topic: topic, samples: samples, viewed: viewed)
    }

    static func verify(in directory: URL, camera: String) throws {
        let input = try Data(contentsOf: directory.appendingPathComponent("reader.stdout"), options: .mappedIfSafe)
        let viewed = try JSONDecoder().decode([[Int64]].self, from: Data(contentsOf: directory.appendingPathComponent("viewed.json")))
        let result = try receipt(readerOutput: input, camera: camera, viewed: viewed)
        try JSONEncoder().encode(result).write(to: directory.appendingPathComponent("bag-reader.json"), options: .withoutOverwriting)
    }
}
