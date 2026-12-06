import Foundation
import WendyE2ETesting

/// Agent subscriptions are appended independently as each public CLI opens its streams.
enum TelemetrySubscriptions {
    static func connected(_ data: Data) throws -> Bool {
        let expected = Set(["StreamLogs client connected", "StreamMetrics client connected", "StreamTraces client connected"])
        var observed = Set<String>()
        for line in data.split(separator: 10, omittingEmptySubsequences: false).dropLast() where line.first == 123 {
            if let message = try WendyFixtureJSON.object(line)["msg"] as? String {
                observed.insert(message)
            }
        }
        return expected.isSubset(of: observed)
    }
}
