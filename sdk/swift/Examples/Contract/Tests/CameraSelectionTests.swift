import Foundation
import WendyCamera
import XCTest

final class CameraSelectionTests: XCTestCase {
    func testRefreshNeverSubstitutesAnotherFeed() throws {
        let cameras = try JSONDecoder().decode([Camera].self, from: Data(
            #"[{"id":"a","name":"USB Camera"},{"id":"b","name":"USB Camera"}]"#.utf8))
        let a = cameras[0], b = cameras[1]
        var choice = CameraSelection()
        choice.update([])
        choice.update([b, a])
        choice.update([a, b])
        XCTAssertEqual(choice.selected(in: cameras), b)
        for inventory in [[], [a], [b, b], [a]] {
            choice.update(inventory)
            XCTAssertNil(choice.selected(in: inventory))
        }
        XCTAssertEqual(choice.selected(in: cameras), b)
        choice.id = a.id
        choice.update([b])
        XCTAssertNil(choice.selected(in: [b]))
        XCTAssertEqual(choice.selected(in: cameras), a)
    }
}
