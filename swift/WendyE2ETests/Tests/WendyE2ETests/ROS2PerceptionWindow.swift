import Foundation
import WendyE2ETesting

/// The fixture records the containerd PID as an integer and the Linux birth ticks as text.
struct ROS2PerceptionPeer: Decodable, Equatable {
    let pid: Int32
    let birth: String

    init(from decoder: any Decoder) throws {
        var row = try decoder.unkeyedContainer()
        pid = try row.decode(Int32.self)
        birth = try row.decode(String.self)
        guard row.isAtEnd else { throw CocoaError(.coderReadCorrupt) }
    }
}

/// The peer publishes these observations by atomically replacing sample.json.
struct ROS2PerceptionSample: Decodable {
    let time: Double
    let heartbeat, images: Int
    let nodes, writers, readers: [String]
}

enum ROS2PerceptionPhase: String {
    case present, recording, departed
    case beforeRemove = "before-remove"
}

struct ROS2PerceptionWindow {
    let name: String
    let phase: ROS2PerceptionPhase
    let start: Double
    private var first: (sample: ROS2PerceptionSample, bytes: Data)?
    private var previous: Double?

    init(name: String, phase: ROS2PerceptionPhase, start: Double) {
        self.name = name
        self.phase = phase
        self.start = start
    }

    mutating func observe(_ bytes: Data, now: Double) throws -> (first: Data, last: Data)? {
        _ = try WendyFixtureJSON.object(bytes)
        let sample = try JSONDecoder().decode(ROS2PerceptionSample.self, from: bytes)
        let source = name + "_source"
        let departed = phase == .departed
        guard start <= sample.time, sample.time <= now, now - sample.time < 1,
            sample.heartbeat > 0, sample.images > 0,
            sample.nodes.contains(name + "_peer"), sample.nodes.contains(name + "_receiver"),
            sample.nodes.contains(source) == !departed,
            sample.writers == (departed ? [] : [source]),
            phase != .recording || sample.readers.contains("rosbag2_recorder")
        else {
            first = nil
            return nil
        }

        if first == nil || previous.map({ sample.time - $0 > 0.8 }) == true {
            first = (sample, bytes)
        }
        previous = sample.time
        guard let first, sample.time - first.sample.time >= 2,
            sample.heartbeat > first.sample.heartbeat,
            departed || sample.images > first.sample.images
        else { return nil }
        return (first.bytes, bytes)
    }

    static func checkDeparture(_ last: Data, beforeRemoval: Data) throws {
        let prior = try JSONDecoder().decode([ROS2PerceptionSample].self, from: beforeRemoval)
        let final = try JSONDecoder().decode(ROS2PerceptionSample.self, from: last)
        guard let before = prior.last, final.heartbeat > before.heartbeat else {
            throw CocoaError(
                .coderReadCorrupt,
                userInfo: [NSLocalizedDescriptionKey: "Stale peer heartbeat after removal"]
            )
        }
    }
}
