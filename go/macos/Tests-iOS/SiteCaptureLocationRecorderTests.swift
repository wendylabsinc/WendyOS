import CoreLocation
import XCTest
@testable import WendyMobile

@MainActor
final class SiteCaptureLocationRecorderTests: XCTestCase {
    func testBestFreshPositionIsSavedEvenAfterTheInitialCompassIsReady() throws {
        let manager = CaptureTestLocationManager()
        let recorder = SiteCaptureLocationRecorder { manager }
        recorder.start()
        recorder.locationManagerDidChangeAuthorization(manager)
        XCTAssertTrue(manager.isUpdatingLocation)
        let now = Date()
        func location(_ accuracy: Double, latitude: Double, at timestamp: Date) -> CLLocation {
            CLLocation(coordinate: .init(latitude: latitude, longitude: 0), altitude: 0,
                       horizontalAccuracy: accuracy, verticalAccuracy: -1, timestamp: timestamp)
        }
        recorder.locationManager(manager, didUpdateLocations: [location(65, latitude: 0.0004, at: now)])
        let heading = CaptureTestHeading()
        heading.time = now
        recorder.locationManager(manager, didUpdateHeading: heading)
        heading.trueDegrees = 0
        recorder.locationManager(manager, didUpdateHeading: heading)
        heading.trueDegrees = 90
        recorder.locationManager(manager, didUpdateHeading: heading)
        XCTAssertTrue(manager.isUpdatingLocation)
        let bestTime = Date()
        recorder.locationManager(manager, didUpdateLocations: [
            location(18, latitude: 0.0002, at: now), location(4, latitude: 0, at: bestTime)
        ])
        recorder.locationManager(manager, didUpdateLocations: [
            location(1, latitude: 0.001, at: now.addingTimeInterval(-60)),
            location(1, latitude: 0.001, at: now.addingTimeInterval(60)),
            location(-1, latitude: 0.001, at: bestTime),
            location(4, latitude: 0.0001, at: Date()),
            location(9, latitude: 0.0002, at: Date())
        ])
        let result = try XCTUnwrap(recorder.stop())
        XCTAssertFalse(manager.isUpdatingLocation)
        XCTAssertEqual(result.position?.horizontalAccuracyMeters, 4)
        XCTAssertEqual(result.position?.latitude, 0)
        XCTAssertEqual(result.position?.longitude, 0)
        XCTAssertEqual(result.position?.timestampUnixMilliseconds, Int64(bestTime.timeIntervalSince1970 * 1000))
        XCTAssertEqual(result.heading?.reference, .trueNorth)
        XCTAssertEqual(result.heading?.degrees, 0)
        XCTAssertEqual(result.heading?.accuracyDegrees, 4)
        XCTAssertNil(recorder.stop())
    }

    func testMagneticHeadingWithoutPositionAndRevocation() throws {
        let manager = CaptureTestLocationManager()
        let recorder = SiteCaptureLocationRecorder { manager }
        recorder.start()
        let heading = CaptureTestHeading()
        recorder.locationManager(manager, didUpdateHeading: heading)
        let saved = try XCTUnwrap(recorder.stop())
        XCTAssertNil(saved.position)
        XCTAssertEqual(saved.heading?.reference, .magneticNorth)
        XCTAssertEqual(saved.heading?.degrees, 275)
        recorder.start()
        heading.time = Date()
        recorder.locationManager(manager, didUpdateHeading: heading)
        manager.status = .denied
        XCTAssertNil(recorder.stop())
    }

    func testScanWithApproximateAccessRequestsPrecisionOnceAndCanSaveAnApproximateFix() throws {
        let manager = CaptureTestLocationManager()
        manager.precision = .reducedAccuracy
        let recorder = SiteCaptureLocationRecorder { manager }
        recorder.start()
        recorder.locationManagerDidChangeAuthorization(manager)
        recorder.locationManagerDidChangeAuthorization(manager)
        XCTAssertEqual(manager.requestedPurposes, ["RoomScanLocation"])
        XCTAssertTrue(manager.isUpdatingLocation)

        let location = CLLocation(coordinate: .init(latitude: 52.3, longitude: 4.9), altitude: 0,
                                  horizontalAccuracy: 3500, verticalAccuracy: -1, timestamp: Date())
        recorder.locationManager(manager, didUpdateLocations: [location])
        let position = try XCTUnwrap(recorder.stop()?.position)
        XCTAssertEqual(position.horizontalAccuracyMeters, 3500)
    }

    func testChangingToApproximateAccessBeforeSavingDropsThePreciseFix() {
        let manager = CaptureTestLocationManager()
        let recorder = SiteCaptureLocationRecorder { manager }
        recorder.start()
        recorder.locationManagerDidChangeAuthorization(manager)
        let location = CLLocation(coordinate: .init(latitude: 52.3, longitude: 4.9), altitude: 0,
                                  horizontalAccuracy: 4, verticalAccuracy: -1, timestamp: Date())
        recorder.locationManager(manager, didUpdateLocations: [location])
        manager.precision = .reducedAccuracy
        XCTAssertNil(recorder.stop()?.position)
    }

    func testFirstWhenInUsePromptAcceptsTheUsersChoiceOfApproximateLocation() {
        let manager = CaptureTestLocationManager()
        manager.status = .notDetermined
        manager.precision = .reducedAccuracy
        let recorder = SiteCaptureLocationRecorder { manager }
        recorder.start()
        XCTAssertEqual(manager.whenInUseRequests, 1)
        manager.status = .authorizedWhenInUse
        recorder.locationManagerDidChangeAuthorization(manager)
        XCTAssertTrue(manager.requestedPurposes.isEmpty)
        XCTAssertTrue(manager.isUpdatingLocation)
        recorder.stop()
    }
}

private final class CaptureTestLocationManager: CLLocationManager {
    var status = CLAuthorizationStatus.authorizedWhenInUse
    var precision = CLAccuracyAuthorization.fullAccuracy
    private(set) var isUpdatingLocation = false
    private(set) var requestedPurposes: [String] = []
    private(set) var whenInUseRequests = 0
    override var authorizationStatus: CLAuthorizationStatus { status }
    override var accuracyAuthorization: CLAccuracyAuthorization { precision }
    override func requestWhenInUseAuthorization() { whenInUseRequests += 1 }
    override func requestTemporaryFullAccuracyAuthorization(withPurposeKey purposeKey: String,
                                                            completion: (@Sendable (Error?) -> Void)? = nil) {
        requestedPurposes.append(purposeKey)
    }
    override func startUpdatingLocation() { isUpdatingLocation = true }
    override func stopUpdatingLocation() { isUpdatingLocation = false }
    override func startUpdatingHeading() {}
    override func stopUpdatingHeading() {}
}

private final class CaptureTestHeading: CLHeading {
    var trueDegrees: Double = -1
    var time = Date()
    override var trueHeading: Double { trueDegrees }
    override var magneticHeading: Double { 275 }
    override var headingAccuracy: Double { 4 }
    override var timestamp: Date { time }
}
