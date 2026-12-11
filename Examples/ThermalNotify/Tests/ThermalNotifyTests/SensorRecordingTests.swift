import Foundation
import Testing
@testable import ThermalNotify

private let topic = "/wendy_device/tc001_max/temperature"
private let epoch = Date(timeIntervalSince1970: 1_800_000_000)
private func sample(_ temperature: Double = 51, at seconds: Double = 0) -> SensorSample {
    SensorSample(topic: topic, stampNs: Int64((epoch.timeIntervalSince1970 + seconds) * 1e9),
        celsius: temperature, x: 12, y: 9, width: 256, height: 192, error: nil)
}
private func measured(_ temperature: Double) -> ThermalReading {
    ThermalReading(celsius: temperature, x: 12, y: 9, provenance: "test calibrated temperature")
}
private func sensorCamera() -> VideoDevice { .with { $0.name = "TOPDON Max"; $0.stableID = "ros2:\(topic)" } }

@Test func sensorFreshnessAndSourceIdentity() throws {
    let input = sample()
    let reading = try input.reading(expectedTopic: topic, now: epoch)
    #expect(reading.celsius == 51 && reading.x == 12 && reading.y == 9)
    #expect(reading.sourceTimestampNs == input.stampNs)
    #expect(throws: MonitorError.self) { try input.reading(expectedTopic: "/other", now: epoch) }
    #expect(throws: MonitorError.self) { try input.reading(expectedTopic: topic, now: epoch.addingTimeInterval(3)) }
    #expect(throws: MonitorError.self) { try input.reading(expectedTopic: topic, now: epoch.addingTimeInterval(-3)) }
    #expect(throws: MonitorError.self) { try sample(.nan).reading(expectedTopic: topic, now: epoch) }
}

@Test func thresholdRequiresFreshSustainedHeatAndCooling() {
    var gate = SensorConfirmation(threshold: 50, duration: 2)
    #expect(gate.observe(sample(50), reading: measured(50), now: 0) == nil)
    #expect(gate.observe(sample(51, at: 1), reading: measured(51), now: 1) == nil)
    #expect(gate.observe(sample(51, at: 2), reading: measured(51), now: 2) == nil)
    #expect(gate.observe(sample(51, at: 3), reading: measured(51), now: 3) != nil)
    #expect(gate.hot)
    #expect(gate.observe(sample(65, at: 4), reading: measured(65), now: 4) == nil)
    gate.invalidate()
    #expect(gate.hot) // Missing data is not evidence of cooling.
    #expect(gate.observe(sample(49, at: 5), reading: measured(49), now: 5) == nil)
    #expect(gate.observe(sample(51, at: 6), reading: measured(51), now: 6) == nil)
    #expect(gate.hot) // A short cool dip cannot rearm.
    #expect(gate.observe(sample(50, at: 7), reading: measured(50), now: 7) == nil)
    #expect(gate.observe(sample(50, at: 8), reading: measured(50), now: 8) == nil)
    #expect(gate.observe(sample(50, at: 9), reading: measured(50), now: 9) != nil)
    #expect(!gate.hot)
    #expect(gate.observe(sample(51, at: 10), reading: measured(51), now: 10) == nil)
    #expect(gate.observe(sample(51, at: 12), reading: measured(51), now: 12) != nil)
}

@Test func duplicateAndMissingFramesCannotConfirmHeat() {
    var gate = SensorConfirmation(threshold: 50, duration: 2)
    let input = sample()
    #expect(gate.observe(input, reading: measured(51), now: 0) == nil)
    #expect(gate.observe(input, reading: measured(51), now: 2) == nil)
    #expect(gate.observe(sample(at: 3), reading: measured(51), now: 3) == nil)
    #expect(gate.observe(sample(at: 7), reading: measured(51), now: 7) == nil)
    #expect(!gate.hot)
    #expect(gate.observe(sample(at: 8), reading: measured(51), now: 8) == nil)
    #expect(gate.observe(sample(at: 9), reading: measured(51), now: 9) != nil)
}

@Test func recordingCarriesMeasurementAndNotificationIdentity() throws {
    var state = AlertState()
    state.threshold = 50
    state.recordingCampaign = "exxon-thermal-alerts"
    var reading = measured(62.4)
    reading.sourceTimestampNs = 1_800_000_000_000_000_000
    let observed = state.observe(camera: sensorCamera(), reading: reading)
    let request = try #require(observed)
    #expect(request.severity == .critical)
    #expect(request.metadata.fields["camera_id"] == nil)
    #expect(request.metadata.fields["camera_stable_id"] == nil)
    #expect(request.title.contains("50°C"))
    #expect(request.body.contains("62.40°C"))
    #expect(request.metadata.fields["recording_event_id"]?.stringValue == request.notificationID)
    let recording = ThermalRecording(campaign: "exxon-thermal-alerts", socketPath: "/test.sock")
    let bootID = UUID().uuidString
    let payload = try recording.payload(request, bootID: bootID, boottimeNanos: 123456)
    let event = try #require(JSONSerialization.jsonObject(with: payload) as? [String: Any])
    #expect(event["name"] as? String == "thermal_threshold_exceeded")
    #expect(event["boot_id"] as? String == bootID)
    #expect(event["client_boottime_nanos"] as? Int == 123456)
    let attributes = try #require(event["attributes"] as? [String: Any])
    #expect(attributes["notification_id"] as? String == request.notificationID)
    #expect(attributes["max_celsius"] as? Double == 62.4)
    #expect(attributes["source_timestamp_ns"] as? String == "1800000000000000000")
    #expect(attributes["source_id"] as? String == "ros2:\(topic)")
}

@Test func cloudBackoffDoesNotSuppressNewRecordingEvents() throws {
    var state = AlertState()
    state.threshold = 50
    let firstObserved = state.observe(camera: sensorCamera(), reading: measured(60))
    let first = try #require(firstObserved)
    _ = state.next(now: epoch)
    state.failed(now: epoch, error: MonitorError("Cloud unavailable"))
    #expect(state.next(now: epoch.addingTimeInterval(1)) == nil)
    #expect(state.observe(camera: sensorCamera(), reading: measured(40)) == nil)
    let secondObserved = state.observe(camera: sensorCamera(), reading: measured(61))
    let second = try #require(secondObserved)
    #expect(first.notificationID != second.notificationID)
    #expect(state.observe(camera: sensorCamera(), reading: measured(62)) == nil)
    // Preserve the existing notification retry identity while the second
    // excursion is independently eligible for local recording.
    #expect(state.next(now: epoch.addingTimeInterval(61))?.request.notificationID == first.notificationID)
}

@Test func recordingConfigurationIsExplicit() throws {
    #expect(try ThermalRecording.configured([:]) == nil)
    #expect(throws: MonitorError.self) {
        try ThermalRecording.configured(["THERMAL_RECORDING_CAMPAIGN": "exxon-thermal-alerts"])
    }
    #expect(try ThermalRecording.configured(["THERMAL_RECORDING_CAMPAIGN": "exxon-thermal-alerts",
        "WENDY_DATA_SOCKET": "/tmp/data.sock"])?.campaign == "exxon-thermal-alerts")
}
