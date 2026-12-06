import Foundation
import Testing

struct ROS2PerceptionWindowTests {
    @Test func peerReceiptPreservesPIDAndTextBirth() throws {
        let decoder = JSONDecoder()
        let receipt = try decoder.decode(
            ROS2PerceptionPeer.self,
            from: Data(#"[12843,"13006"]"#.utf8)
        )
        #expect(receipt.pid == 12843 && receipt.birth == "13006")
        for input in [#"[12843,13006]"#, #"["12843","13006"]"#, #"[12843]"#, #"[12843,"13006",0]"#]
        {
            #expect(throws: (any Error).self) {
                try decoder.decode(ROS2PerceptionPeer.self, from: Data(input.utf8))
            }
        }
    }

    private func sample(
        _ time: Double,
        heartbeat: Int,
        images: Int,
        departed: Bool = false,
        recorder: Bool = true
    ) throws -> Data {
        try JSONSerialization.data(withJSONObject: [
            "time": time, "heartbeat": heartbeat, "images": images,
            "nodes": ["test_peer", "test_receiver"] + (departed ? [] : ["test_source"]),
            "writers": departed ? [] : ["test_source"],
            "readers": recorder ? ["rosbag2_recorder"] : [],
            "extension": ["retained": true],
        ])
    }

    @Test func recordingRequiresItsReaderAndBothCountersAcrossTwoContinuousSeconds() throws {
        var window = ROS2PerceptionWindow(name: "test", phase: .recording, start: 5)
        for t in 0...6 {
            let time = 5 + Double(t) / 2
            let bytes = try sample(time, heartbeat: 1 + t, images: 4, recorder: t > 1)
            #expect(try window.observe(bytes, now: time) == nil)
        }
        let last = try sample(8.5, heartbeat: 8, images: 5)
        let pair = try #require(try window.observe(last, now: 8.5))
        #expect(pair.last == last)
        let first = try JSONSerialization.jsonObject(with: pair.first) as? [String: Any]
        #expect(first?["time"] as? Double == 6)
        #expect((first?["extension"] as? [String: Bool])?["retained"] == true)
    }

    @Test func departureAllowsStationaryImagesAndRequiresHeartbeatBeyondRemoval() throws {
        var window = ROS2PerceptionWindow(name: "test", phase: .departed, start: 5)
        for t in [5.0, 5.5, 6.5, 7.0, 7.5, 8.0] {
            let next = try sample(t, heartbeat: Int(t * 2), images: 9, departed: true)
            #expect(try window.observe(next, now: t) == nil)
        }
        let last = try sample(8.5, heartbeat: 31, images: 9, departed: true)
        let pair = try #require(try window.observe(last, now: 8.5))
        let earlier = try sample(4, heartbeat: 30, images: 9)
        try ROS2PerceptionWindow.checkDeparture(
            pair.last,
            beforeRemoval: Data("[".utf8) + earlier + Data("]".utf8)
        )
        #expect(throws: CocoaError.self) {
            try ROS2PerceptionWindow.checkDeparture(
                pair.last,
                beforeRemoval: Data("[".utf8) + last + Data("]".utf8)
            )
        }
    }
}
