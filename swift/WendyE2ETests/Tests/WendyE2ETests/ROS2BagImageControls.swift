import Foundation
import Testing

struct ROS2BagImageControls {
    private let camera = "pexposure"
    private let viewed: [[Int64]] = [[0, 1], [1, 2], [2, 3]]
    private var topic: String { "/" + camera + "/image_raw" }

    private func image(phase: Int, sequence: Int) -> [String: Any] {
        let marker = "10" + ["00", "01", "10"][phase] + String(repeating: "0", count: 16 - String(sequence, radix: 2).count)
            + String(sequence, radix: 2)
        var pixels = Data()
        let bits = Array(marker)
        for row in 0..<4 {
            var line = Data()
            for bit in bits[(row * 5)..<(row * 5 + 5)] {
                line.append(Data(repeating: bit == "1" ? 224 : 32, count: 64))
            }
            for _ in 0..<60 { pixels.append(line) }
        }
        return ["topic": topic, "frameID": camera, "encoding": "mono8", "width": 320, "height": 240,
                "step": 320, "endian": 0, "arrival": 100 + sequence, "seconds": 1,
                "nanoseconds": sequence * 125_000_000, "plane": pixels.base64EncodedString()]
    }

    private func check(_ images: [[String: Any]], extraTopic: Bool = false, live: [[Int64]]? = nil) throws -> ROS2BagImages.Receipt {
        var topics = [[topic, "sensor_msgs/msg/Image", "cdr"]]
        if extraTopic { topics.append(["/empty", "sensor_msgs/msg/Image", "cdr"]) }
        let rows: [[String: Any]] = [["topics": topics]] + images + [["count": images.count]]
        var wire = Data()
        for row in rows {
            wire.append(try JSONSerialization.data(withJSONObject: row))
            wire.append(10)
        }
        return try ROS2BagImages.receipt(readerOutput: wire, camera: camera, viewed: live ?? viewed)
    }

    @Test func checksEveryPixelBeyondTheExposureMarker() throws {
        var images = (0..<3).map { image(phase: $0, sequence: $0 + 1) }
        let receipt = try check(images)
        #expect(receipt.viewed == viewed && receipt.samples[2] == [2, 3, 1_375_000_000, 103])
        let encoded = try #require(images[0]["plane"] as? String)
        var plane = try #require(Data(base64Encoded: encoded))
        let marker = try ROS2Exposure(plane)
        plane[0] ^= 1
        #expect(try ROS2Exposure(plane) == marker)
        images[0]["plane"] = plane.base64EncodedString()
        #expect(throws: ROS2BagImages.Invalid.self) { try check(images) }
    }

    @Test func rejectsUnrelatedTopicsTimesAndMissingLiveFrames() throws {
        let images = (0..<3).map { image(phase: $0, sequence: $0 + 1) }
        #expect(throws: ROS2BagImages.Invalid.self) { try check(images, extraTopic: true) }
        #expect(throws: ROS2BagImages.Invalid.self) { try check(images, live: [[0, 1], [1, 4], [2, 3]]) }
        for (field, value) in [("arrival", 101), ("seconds", 2), ("step", 321), ("endian", 1)] {
            var changed = images
            changed[1][field] = value
            #expect(throws: ROS2BagImages.Invalid.self) { try check(changed) }
        }
    }
}
