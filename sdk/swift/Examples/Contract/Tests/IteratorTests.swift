import Foundation
import XCTest
import WendyKit

final class IteratorTests: XCTestCase {
    @MainActor func testIteratorTerminatesAfterThrowing() async throws {
        let device = try await Device.connect(tenant: "fixture", asset: "test", login: Data([1]))
        defer { device.close() }
        let stream = try await device.open("loss")
        defer { stream.close() }
        var iterator = stream.makeAsyncIterator()
        let first = try await iterator.next()
        XCTAssertEqual(first, Data([1]))
        do {
            _ = try await iterator.next()
            XCTFail("Expected loss of connection")
        } catch WendyClientError.disconnected {}
        let end = try await iterator.next()
        XCTAssertNil(end)
    }
}
