import CoreLocation
import XCTest
@testable import WendyMobile

@MainActor
final class SiteCaptureLocationRecorderTests: XCTestCase {
    func testFreshFixAndInitialCompassAreSavedIndependently() throws {
        let manager = CaptureTestLocationManager()
        let recorder = SiteCaptureLocationRecorder { manager }
        recorder.start()
        let now = Date()
        func location(_ timestamp: Date, accuracy: Double) -> CLLocation {
            CLLocation(coordinate: .init(latitude: 0, longitude: 0), altitude: 0,
                       horizontalAccuracy: accuracy, verticalAccuracy: -1, timestamp: timestamp)
        }
        recorder.locationManager(manager, didUpdateLocations: [
            location(now.addingTimeInterval(-60), accuracy: 1), location(now, accuracy: -1),
            location(now, accuracy: 7)
        ])
        let heading = CaptureTestHeading()
        heading.time = now
        recorder.locationManager(manager, didUpdateHeading: heading)
        heading.trueDegrees = 0
        recorder.locationManager(manager, didUpdateHeading: heading)
        heading.trueDegrees = 90
        recorder.locationManager(manager, didUpdateHeading: heading)
        let result = try XCTUnwrap(recorder.stop())
        XCTAssertEqual(result.position?.horizontalAccuracyMeters, 7)
        XCTAssertEqual(result.position?.timestampUnixMilliseconds, Int64(now.timeIntervalSince1970 * 1000))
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
}

private final class CaptureTestLocationManager: CLLocationManager {
    var status = CLAuthorizationStatus.authorizedWhenInUse
    override var authorizationStatus: CLAuthorizationStatus { status }
    override func startUpdatingLocation() {}
    override func stopUpdatingLocation() {}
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
