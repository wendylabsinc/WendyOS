import Foundation
import Synchronization

/// Runs synchronous host work on a dispatch queue while the calling task suspends.
public enum BlockingWork {
    /// Returns the result or propagates the operation’s error.
    ///
    /// By default, cancellation skips queued work or discards a successful result after the
    /// operation finishes. It cannot interrupt a running call. Set `unlessCancelled` to false for
    /// cleanup that must run even in a cancelled task.
    public static func run<Value: Sendable>(
        on queue: DispatchQueue,
        unlessCancelled: Bool = true,
        _ operation: @escaping @Sendable () throws -> Value
    ) async throws -> Value {
        let cancelled = Mutex(false)
        return try await withTaskCancellationHandler {
            if unlessCancelled { try Task.checkCancellation() }
            let value = try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Value, Error>) in
                queue.async {
                    continuation.resume(with: Result {
                        if unlessCancelled, cancelled.withLock({ $0 }) { throw CancellationError() }
                        return try operation()
                    })
                }
            }
            if unlessCancelled { try Task.checkCancellation() }
            return value
        } onCancel: {
            cancelled.withLock { $0 = true }
        }
    }
}
