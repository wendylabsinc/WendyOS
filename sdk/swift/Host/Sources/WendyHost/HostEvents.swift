@_spiOnly import CWendyHost
import Foundation

/// An ordered event sequence with one active reader per source.
///
/// Iterate once and route events to interested views. A second iterator for the same source can
/// throw ``WendyError`` with code ``FailureCode/serviceBusy``. Use one ``PreviewSession`` per
/// independent camera subscription.
public struct HostEvents: AsyncSequence, Sendable {
    /// An event containing its session and stream identifiers.
    public typealias Element = BridgeEvent
    fileprivate let preview: PreviewSession?

    /// Reserves a reader until the iterator finishes or is released.
    public func makeAsyncIterator() -> AsyncIterator {
        AsyncIterator(reader: Reader(preview: preview))
    }

    /// Pulls ordered events in batches. Advance the iterator from one task at a time.
    public struct AsyncIterator: AsyncIteratorProtocol {
        private var reader: Reader?
        private var pending: ArraySlice<BridgeEvent> = []

        fileprivate init(reader: Reader) { self.reader = reader }

        /// Suspends until an event arrives or the source closes. Returns nil on closure and throws
        /// on cancellation, an unavailable reader or invalid event data.
        public mutating func next() async throws -> BridgeEvent? {
            guard let reader else { return nil }
            do {
                try Task.checkCancellation()
                if pending.isEmpty { pending = try await reader.nextBatch()[...] }
                try Task.checkCancellation()
                if !reader.isClosed, let event = pending.popFirst() { return event }
                self.reader = nil
                pending = []
                return nil
            } catch {
                self.reader = nil
                pending = []
                throw error
            }
        }
    }

    /// The iterator owns the native wait registration. Leaving a for-await
    /// loop releases it even when no task cancellation is involved.
    fileprivate final class Reader: Sendable {
        private enum Source: Sendable {
            case host(UInt64)
            case preview(PreviewSession)
            case unavailable
        }

        private let source: Source
        private static let waits = DispatchQueue(label: "dev.wendy.host.events", qos: .userInitiated, attributes: .concurrent)

        init(preview: PreviewSession?) {
            if let preview {
                source = preview.acquireReader() ? .preview(preview) : .unavailable
            } else {
                let id = WDEventReaderCreate()
                source = id == 0 ? .unavailable : .host(id)
            }
        }

        var isClosed: Bool {
            if case .preview(let preview) = source { return preview.isClosed }
            return false
        }

        func nextBatch() async throws -> [BridgeEvent] {
            try await withTaskCancellationHandler {
                try await BlockingWork.run(on: Self.waits) { [source] in
                    switch source {
                    case .host(let id):
                        return try HostSession.readEvents(WDEventReaderNext(id))
                    case .preview(let preview):
                        return try HostSession.readEvents(WDPreviewWait(preview.id))
                    case .unavailable:
                        throw WendyError(message: "The event feed is unavailable or already has a reader.", code: .serviceBusy)
                    }
                }
            } onCancel: {
                switch self.source {
                case .host(let id): WDEventReaderCancel(id)
                case .preview(let preview): preview.cancel()
                case .unavailable: break
                }
            }
        }

        deinit {
            switch source {
            case .host(let id): WDEventReaderCancel(id)
            case .preview(let preview): preview.releaseReader()
            case .unavailable: break
            }
        }
    }
}

extension HostSession {
    /// The app-wide feed for login, logs, cameras and VPN failures. Cancelling the consumer leaves
    /// the host running. Release the iterator before attaching another reader.
    public var events: HostEvents { HostEvents(preview: nil) }
}

extension PreviewSession {
    /// The video and error feed for this preview. Cancelling a pending read retires this preview
    /// alone. Await ``PreviewSession/close()`` after exiting the loop.
    public var events: HostEvents { HostEvents(preview: self) }
}
