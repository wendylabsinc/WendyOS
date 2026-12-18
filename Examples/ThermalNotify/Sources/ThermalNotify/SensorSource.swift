import Foundation

/// Compact readings from sensor_source.py, which validates the ROS Image grid.
/// Only this mode is used by the Exxon profile; it never opens a video stream.
struct SensorSample: Codable, Sendable {
    let topic: String
    let stampNs: Int64
    let celsius: Double?
    let x: Int?
    let y: Int?
    let width: Int?
    let height: Int?
    let error: String?

    func reading(expectedTopic: String, now: Date = .now) throws -> ThermalReading {
        let age = now.timeIntervalSince1970 - Double(stampNs) / 1e9
        guard topic == expectedTopic, error == nil, stampNs > 0, age >= -2, age < 3,
              let celsius, celsius.isFinite, (-273.15...655.34).contains(celsius),
              let width, let height, width == 256, height == 192,
              let x, let y, (0..<width).contains(x), (0..<height).contains(y) else {
            throw MonitorError(error ?? "No fresh, valid TC001 Max temperature reading")
        }
        var result = ThermalReading(celsius: celsius, x: x, y: y,
            provenance: "Wendy TC001 Max sensor grid, signed Celsius × 50, topic \(topic)")
        result.sourceTimestampNs = stampNs
        return result
    }
}

/// Confirmation is based on distinct acquisition timestamps and elapsed local
/// monotonic time. Losing data resets confirmation, never the hot latch.
struct SensorConfirmation {
    let threshold: Double
    let duration: TimeInterval
    private var lastStamp: Int64 = 0
    private var lastTime: TimeInterval?
    private var since: TimeInterval?
    private var candidateHot = false
    private(set) var hot = false

    init(threshold: Double, duration: TimeInterval) { self.threshold = threshold; self.duration = duration }

    mutating func invalidate() { since = nil; lastTime = nil }

    mutating func observe(_ sample: SensorSample, reading: ThermalReading,
                          now: TimeInterval) -> ThermalReading? {
        guard sample.stampNs > lastStamp else { invalidate(); return nil }
        lastStamp = sample.stampNs
        let nextHot = reading.celsius > threshold + 1e-9
        if since == nil || nextHot != candidateHot || lastTime.map({ now < $0 || now - $0 >= 3 }) == true {
            since = now
        }
        candidateHot = nextHot
        lastTime = now
        guard nextHot != hot, now - (since ?? now) >= duration else { return nil }
        hot = nextHot
        return reading
    }
}

enum SensorSource {
    static func monitor(topic: String, threshold: Double, hold: Double,
                        alerts: AlertCoordinator) async throws {
        var confirmation = SensorConfirmation(threshold: threshold, duration: hold)
        let camera: VideoDevice = .with {
            $0.name = "TOPDON TC001 Max"
            $0.stableID = "ros2:\(topic)"
        }
        log("Monitoring \(topic); threshold \(threshold)°C, confirmation \(hold)s; thermal only.")
        // Input is a private pipe from the supervised local ROS reader. It sends
        // only compact maxima (not the 98 kB image); EOF terminates this app.
        while let line = readLine() {
            try Task.checkCancellation()
            do {
                guard line.utf8.count <= 4096 else { throw MonitorError("Oversized thermal reading") }
                let sample = try JSONDecoder().decode(SensorSample.self, from: Data(line.utf8))
                let reading = try sample.reading(expectedTopic: topic)
                if let transition = confirmation.observe(sample, reading: reading,
                    now: ProcessInfo.processInfo.systemUptime) {
                    await alerts.observe(camera: camera, reading: transition)
                }
            } catch {
                confirmation.invalidate()
                log("Thermal source unavailable: \(error)")
            }
        }
        throw MonitorError("Thermal sensor reader closed its pipe")
    }
}
