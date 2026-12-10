import CoreLocation
import Foundation

// CLLocationManager delivers callbacks on the run loop where it was created.
@MainActor
final class SiteCaptureLocationRecorder: NSObject, SiteCaptureLocationRecording, @preconcurrency CLLocationManagerDelegate {
    private static let trueNorthWaitMilliseconds: Int64 = 2_000
    private let makeManager: () -> CLLocationManager
    private var manager: CLLocationManager?
    private var startedAt = Date.distantFuture
    private var position: (sample: SiteCaptureLocation.Position, requiresFullAccuracy: Bool)?
    private var heading: SiteCaptureLocation.Heading?

    init(makeManager: @escaping () -> CLLocationManager = CLLocationManager.init) {
        self.makeManager = makeManager
    }

    func start() {
        guard manager == nil else { return }
        startedAt = Date()
        let manager = makeManager()
        self.manager = manager
        manager.desiredAccuracy = kCLLocationAccuracyBest
        manager.distanceFilter = kCLDistanceFilterNone
        manager.pausesLocationUpdatesAutomatically = false
        manager.headingFilter = kCLHeadingFilterNone
        manager.delegate = self
        if manager.authorizationStatus == .notDetermined {
            manager.requestWhenInUseAuthorization()
        } else if authorized(manager), manager.accuracyAuthorization == .reducedAccuracy {
            manager.requestTemporaryFullAccuracyAuthorization(withPurposeKey: "RoomScanLocation", completion: nil)
        }
        // Core Location calls locationManagerDidChangeAuthorization on creation
        // as well as after the user answers the permission prompt.
    }

    @discardableResult
    func stop() -> SiteCaptureLocation? {
        guard let manager else { return nil }
        self.manager = nil
        manager.delegate = nil
        manager.stopUpdatingHeading()
        manager.stopUpdatingLocation()
        defer { position = nil; heading = nil }
        discardRevokedPosition(manager)
        guard authorized(manager), position != nil || heading != nil else { return nil }
        return SiteCaptureLocation(position: position?.sample, heading: heading)
    }

    private func authorized(_ manager: CLLocationManager) -> Bool {
        manager.authorizationStatus == .authorizedWhenInUse || manager.authorizationStatus == .authorizedAlways
    }

    private func discardRevokedPosition(_ manager: CLLocationManager) {
        if position?.requiresFullAccuracy == true, manager.accuracyAuthorization != .fullAccuracy {
            position = nil
        }
    }

    func locationManagerDidChangeAuthorization(_ manager: CLLocationManager) {
        guard self.manager === manager else { return }
        guard authorized(manager) else {
            manager.stopUpdatingHeading()
            manager.stopUpdatingLocation()
            position = nil
            heading = nil
            return
        }
        discardRevokedPosition(manager)
        manager.startUpdatingLocation()
        if CLLocationManager.headingAvailable() { manager.startUpdatingHeading() }
    }

    func locationManager(_ manager: CLLocationManager, didUpdateLocations locations: [CLLocation]) {
        guard self.manager === manager, authorized(manager) else { return }
        let now = Date()
        discardRevokedPosition(manager)
        for location in locations where location.timestamp >= startedAt && location.timestamp <= now {
            let fix = SiteCaptureLocation.Position(
                latitude: location.coordinate.latitude, longitude: location.coordinate.longitude,
                horizontalAccuracyMeters: location.horizontalAccuracy,
                timestampUnixMilliseconds: Int64(location.timestamp.timeIntervalSince1970 * 1000)
            )
            if fix.isValid, fix.horizontalAccuracyMeters < (position?.sample.horizontalAccuracyMeters ?? .infinity) {
                position = (fix, manager.accuracyAuthorization == .fullAccuracy)
            }
        }
    }

    func locationManager(_ manager: CLLocationManager, didUpdateHeading reading: CLHeading) {
        let now = Date()
        guard self.manager === manager, authorized(manager), reading.timestamp >= startedAt, reading.timestamp <= now else { return }
        // Keep the initial device-top bearing. A true-north fix can supersede an
        // initial magnetic reading while Core Location acquires the position.
        let timestamp = Int64(reading.timestamp.timeIntervalSince1970 * 1000)
        let hasTrueHeading = (0..<360).contains(reading.trueHeading)
        let fix = SiteCaptureLocation.Heading(
            degrees: hasTrueHeading ? reading.trueHeading : reading.magneticHeading,
            reference: hasTrueHeading ? .trueNorth : .magneticNorth,
            accuracyDegrees: reading.headingAccuracy, timestampUnixMilliseconds: timestamp
        )
        if fix.isValid {
            if let heading {
                let elapsed = timestamp - heading.timestampUnixMilliseconds
                if heading.reference == .magneticNorth, hasTrueHeading, (0...Self.trueNorthWaitMilliseconds).contains(elapsed) {
                    self.heading = fix
                }
            } else {
                heading = fix
            }
        }
        if let heading {
            let elapsed = Int64(now.timeIntervalSince1970 * 1000) - heading.timestampUnixMilliseconds
            if heading.reference == .trueNorth || elapsed > Self.trueNorthWaitMilliseconds {
                manager.stopUpdatingHeading()
            }
        }
    }
}
