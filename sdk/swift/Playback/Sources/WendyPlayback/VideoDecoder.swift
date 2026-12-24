// Adapted from wendy-sandbox/desktop-native H264VideoDecoder.swift.
import Foundation

/// Splits an Annex-B H.264 byte stream into NAL units.
///
/// Handles 3- and 4-byte start codes (`00 00 01` / `00 00 00 01`) and start
/// codes split across `append` calls (network chunk boundaries). A NAL unit is
/// only emitted once the *next* start code is seen — that start code is what
/// delimits the current NAL's end — so the final NAL of a stream stays buffered
/// until more data arrives. This is inherent to Annex-B framing and is fine for
/// a continuous camera stream.
///
/// Pure value type with no CoreMedia dependency, so the byte-level logic (where
/// framing bugs hide) is unit-testable in isolation. NAL-type routing and
/// decoding live in `VideoDecoder`.
struct AnnexBParser {
    private var buffer: [UInt8] = []

    /// Append a chunk and return any NAL units completed by it (start code stripped).
    mutating func append(_ chunk: Data) -> [Data] {
        // Bound malformed or unterminated input before appending another chunk.
        if buffer.count + chunk.count > 16 * 1024 * 1024 { buffer.removeAll(keepingCapacity: false) }
        guard chunk.count <= 16 * 1024 * 1024 else { return [] }
        buffer.append(contentsOf: chunk)
        var nals: [Data] = []
        while true {
            guard let first = findStartCode(from: 0) else {
                // No start code in the buffer. Drop leading garbage but keep the
                // last 3 bytes: a start code may straddle this chunk and the next.
                if buffer.count > 3 { buffer.removeFirst(buffer.count - 3) }
                return nals
            }
            if first.index > 0 { buffer.removeFirst(first.index) }
            guard let next = findStartCode(from: first.length) else { return nals }
            let nalStart = first.length
            let nalEnd = next.index
            if nalEnd > nalStart { nals.append(Data(buffer[nalStart ..< nalEnd])) }
            buffer.removeFirst(next.index)
        }
    }

    /// Finds the next Annex-B start code at or after `startIndex`.
    /// Returns its offset and length (3 or 4), or nil if none is fully present.
    private func findStartCode(from startIndex: Int) -> (index: Int, length: Int)? {
        guard buffer.count >= 3, startIndex < buffer.count - 2 else { return nil }
        var index = max(0, startIndex)
        while index <= buffer.count - 3 {
            if buffer[index] == 0, buffer[index + 1] == 0 {
                if buffer[index + 2] == 1 { return (index, 3) }
                if index <= buffer.count - 4, buffer[index + 2] == 0, buffer[index + 3] == 1 {
                    return (index, 4)
                }
            }
            index += 1
        }
        return nil
    }
}

import AVFoundation
import CoreMedia
import Observation

/// The visible progress of a live stream across the decoder’s attached displays.
public enum VideoPresentationState: Sendable, Equatable {
    /// The decoder is new or has been reset.
    case idle
    /// Playback has started and awaits a display or its first picture.
    case opening
    /// At least one attached display recently advanced.
    case playing
    /// No attached display advanced within the timeout. This can occur before the first picture.
    case stalled
}

/// Presents one live Annex B H.264 stream on one or more displays.
///
/// Retain the decoder on the main actor and pass it to each ``CameraSurface``. Feed chunks in
/// order. Call ``reset()`` before changing streams or after stopping the network task. The decoder
/// never opens or retries a connection.
@available(macOS 15.0, *)
@MainActor
@Observable
public final class VideoDecoder<Sink: Keyframes> {
    private final class WeakLayer {
        weak var value: AVSampleBufferDisplayLayer?
        var submitted = false
        var displayed = 0
        var wasReady = false
        init(_ value: AVSampleBufferDisplayLayer) { self.value = value }
    }
    private var layers: [WeakLayer] = []
    private var displayLayers: [AVSampleBufferDisplayLayer] { layers.compactMap(\.value) }
    @ObservationIgnored private var parser = AnnexBParser()
    @ObservationIgnored private var sps: Data?
    @ObservationIgnored private var pps: Data?
    private var formatDescription: CMVideoFormatDescription?
    @ObservationIgnored private(set) var currentAU = [Data]()
    @ObservationIgnored private(set) var pictureBytes = 0
    @ObservationIgnored private var frameCount = 0
    /// The retained keyframe consumer supplied at initialization.
    public let calibrationFrames: Sink
    /// Observable display progress. Incoming bytes alone cannot move this state to playing.
    public private(set) var presentationState = VideoPresentationState.idle
    /// Local time when the decoder last observed a new picture on any display. Detaching the last
    /// display or resetting clears this value.
    public private(set) var lastPresentedAt: Date?
    private let stallTimeout: Duration
    @ObservationIgnored private var monitor: Task<Void, Never>?
    @ObservationIgnored private var lastProgress = ContinuousClock.now
    @ObservationIgnored private var onStall: (@MainActor () -> Void)?

    /// Creates a decoder with a keyframe consumer and a display stall timeout.
    ///
    /// The timeout starts when playback has begun and a display is attached. It also applies while
    /// waiting for the first picture. Set it longer than the expected interval between pictures.
    public init(sink: Sink, stallTimeout: Duration = .seconds(5)) {
        self.calibrationFrames = sink
        self.stallTimeout = stallTimeout
    }

    deinit { monitor?.cancel() }

    /// Coded dimensions in pixels, available once the stream supplies valid H.264 parameter sets.
    public var imageSize: (width: Int, height: Int)? {
        guard let formatDescription else { return nil }
        let size = CMVideoFormatDescriptionGetDimensions(formatDescription)
        return (Int(size.width), Int(size.height))
    }

    /// Whether a live display layer is attached, even if it has yet to show a picture.
    public var hasAttachedDisplay: Bool { layers.contains { $0.value != nil } }

    /// True while at least one attached renderer has recent presentation progress.
    public var isDisplaying: Bool { presentationState == .playing }

    /// Adds a display using aspect-fit scaling. The decoder holds a weak reference. Retain the
    /// layer and call ``detach(layer:)`` when removing it. SwiftUI surfaces handle both operations.
    public func attach(layer: AVSampleBufferDisplayLayer) {
        guard !layers.contains(where: { $0.value === layer }) else { return }
        layer.videoGravity = .resizeAspect
        layers.removeAll { $0.value == nil }
        layers.append(WeakLayer(layer))
        startMonitorIfNeeded()
    }

    /// Clears this layer’s image and stops sending it frames. With no displays, stall detection
    /// pauses until the next attachment.
    public func detach(layer: AVSampleBufferDisplayLayer) {
        guard layers.contains(where: { $0.value === layer }) else { return }
        layers.removeAll { $0.value == nil || $0.value === layer }
        layer.sampleBufferRenderer.flush(removingDisplayedImage: true, completionHandler: nil)
        if layers.isEmpty { stopMonitor() }
    }

    /// Starts monitoring before the first network read.
    ///
    /// The main-actor callback fires once on each transition to stalled. Presentation resumes
    /// automatically if new pictures arrive. The decoder retains the callback until reset or
    /// replacement, so capture the decoder weakly if needed.
    public func beginPlayback(onStall: (@MainActor () -> Void)? = nil) {
        self.onStall = onStall
        presentationState = .opening
        startMonitorIfNeeded()
    }

    private func startMonitorIfNeeded() {
        guard monitor == nil, presentationState != .idle, !layers.isEmpty else { return }
        lastProgress = .now
        monitor = Task { [weak self] in
            while !Task.isCancelled {
                do { try await Task.sleep(for: .milliseconds(200)) } catch { return }
                guard let self else { return }
                await self.measureProgress()
            }
        }
    }

    private func stopMonitor() {
        monitor?.cancel()
        monitor = nil
        lastPresentedAt = nil
        if presentationState != .idle { presentationState = .opening }
    }

    private func measureProgress() async {
        if layers.contains(where: { $0.value == nil }) { layers.removeAll { $0.value == nil } }
        guard !layers.isEmpty else { stopMonitor(); return }
        var advanced = false
        for binding in layers where binding.submitted {
            guard let layer = binding.value else { continue }
            let metrics = await layer.sampleBufferRenderer.videoPerformanceMetrics
            // A reset or a SwiftUI rebind can happen while AVFoundation replies.
            guard !Task.isCancelled, layers.contains(where: { $0 === binding }) else { return }
            let ready = layer.isReadyForDisplay
            // Ready is sticky. Only a rising edge or new non-dropped frames
            // count. Repeated NALs, traffic and enqueue calls cannot refresh it.
            let displayed = metrics.map { max(0, $0.totalNumberOfFrames - $0.numberOfDroppedFrames - $0.numberOfCorruptedFrames) }
            if ready && (!binding.wasReady || (displayed ?? 0) > binding.displayed) { advanced = true }
            binding.wasReady = ready
            if let displayed { binding.displayed = displayed }
        }
        if advanced {
            lastProgress = .now
            lastPresentedAt = Date()
            if presentationState != .playing { presentationState = .playing }
        } else if presentationState != .stalled && lastProgress.duration(to: .now) >= stallTimeout {
            presentationState = .stalled
            onStall?()
        }
    }

    /// Returns to idle, discards buffered bytes, resets the keyframe consumer and clears the images
    /// on all attached displays. The displays stay attached for the next stream.
    public func reset() {
        stopMonitor()
        presentationState = .idle
        onStall = nil
        layers = displayLayers.map(WeakLayer.init)
        calibrationFrames.reset()
        parser = AnnexBParser()
        sps = nil
        pps = nil
        formatDescription = nil
        discardPicture()
        frameCount = 0
        displayLayers.forEach { $0.sampleBufferRenderer.flush(removingDisplayedImage: true, completionHandler: nil) }
    }

    /// Appends an ordered chunk of Annex B bytes and begins playback if idle.
    ///
    /// Chunks may split start codes or pictures. The decoder buffers partial input until the next
    /// boundary and drops pictures without a usable format or consumer.
    public func feed(_ chunk: Data) {
        if presentationState == .idle { beginPlayback() }
        for nal in parser.append(chunk) {
            process(nal: nal)
        }
    }

    // MARK: - NAL routing

    private func process(nal: Data) {
        guard let first = nal.first else { return }
        let nalType = first & 0x1F
        switch nalType {
        case 9: // Access Unit Delimiter
            flushAccessUnit()
        case 7: // SPS
            flushAccessUnit()
            sps = nal
            rebuildFormatDescription()
        case 8: // PPS
            pps = nal
            rebuildFormatDescription()
        case 1, 5: // Coded slice / IDR slice
            // A first_mb_in_slice of zero starts a picture. Never accept a
            // continuation after joining mid-picture or discarding an overflow.
            guard nal.count >= 2 else { discardPicture(); return }
            if nal[nal.startIndex + 1] & 0x80 != 0 {
                flushAccessUnit()
            } else if currentAU.isEmpty {
                return
            }
            guard currentAU.count < 4096, pictureBytes + nal.count <= 16 * 1024 * 1024 else {
                discardPicture()
                return
            }
            currentAU.append(nal)
            pictureBytes += nal.count
        default:
            break
        }
    }

    // MARK: - Access unit -> display layer

    private func discardPicture() {
        currentAU.removeAll()
        pictureBytes = 0
    }

    private func flushAccessUnit() {
        guard !currentAU.isEmpty, let formatDescription, (!displayLayers.isEmpty || calibrationFrames.isEnabled) else {
            discardPicture()
            return
        }

        let keyframe = currentAU.contains { ($0.first ?? 0) & 0x1f == 5 }

        // Build AVCC payload: [4-byte big-endian length][NAL] repeated.
        var avcc = Data()
        for nal in currentAU {
            let length = UInt32(nal.count).bigEndian
            withUnsafeBytes(of: length) { avcc.append(contentsOf: $0) }
            avcc.append(nal)
        }
        discardPicture()

        var blockBuffer: CMBlockBuffer?
        guard CMBlockBufferCreateWithMemoryBlock(
            allocator: nil, memoryBlock: nil, blockLength: avcc.count,
            blockAllocator: nil, customBlockSource: nil,
            offsetToData: 0, dataLength: avcc.count,
            flags: kCMBlockBufferAssureMemoryNowFlag, blockBufferOut: &blockBuffer
        ) == noErr, let blockBuffer else { return }

        guard avcc.withUnsafeBytes({ raw in
            CMBlockBufferReplaceDataBytes(
                with: raw.baseAddress!, blockBuffer: blockBuffer,
                offsetIntoDestination: 0, dataLength: avcc.count
            )
        }) == noErr else { return }

        var timing = CMSampleTimingInfo(
            duration: CMTime(value: 1, timescale: 30),
            presentationTimeStamp: CMTime(value: Int64(frameCount), timescale: 30),
            decodeTimeStamp: .invalid
        )
        var sampleBuffer: CMSampleBuffer?
        guard CMSampleBufferCreateReady(
            allocator: nil, dataBuffer: blockBuffer, formatDescription: formatDescription,
            sampleCount: 1, sampleTimingEntryCount: 1, sampleTimingArray: &timing,
            sampleSizeEntryCount: 1, sampleSizeArray: [avcc.count], sampleBufferOut: &sampleBuffer
        ) == noErr, let sampleBuffer else { return }

        if let attachments = CMSampleBufferGetSampleAttachmentsArray(sampleBuffer, createIfNecessary: true),
           CFArrayGetCount(attachments) > 0 {
            let attachment = unsafeBitCast(CFArrayGetValueAtIndex(attachments, 0), to: CFMutableDictionary.self)
            CFDictionarySetValue(attachment,
                Unmanaged.passUnretained(kCMSampleAttachmentKey_DisplayImmediately).toOpaque(),
                Unmanaged.passUnretained(kCFBooleanTrue).toOpaque())
        }
        if keyframe { calibrationFrames.accept(sampleBuffer, sequence: UInt64(frameCount), received: Date()) }
        for binding in layers {
            guard let layer = binding.value else { continue }
            binding.submitted = true
            if layer.sampleBufferRenderer.status == .failed { layer.sampleBufferRenderer.flush() }
            layer.sampleBufferRenderer.enqueue(sampleBuffer)
        }
        frameCount += 1
    }

    // MARK: - Format description

    private func rebuildFormatDescription() {
        guard let sps, let pps else { return }
        var desc: CMVideoFormatDescription?
        sps.withUnsafeBytes { spsRaw in
            pps.withUnsafeBytes { ppsRaw in
                let spsPtr = spsRaw.baseAddress!.assumingMemoryBound(to: UInt8.self)
                let ppsPtr = ppsRaw.baseAddress!.assumingMemoryBound(to: UInt8.self)
                var params: [UnsafePointer<UInt8>] = [spsPtr, ppsPtr]
                var sizes: [Int] = [sps.count, pps.count]
                CMVideoFormatDescriptionCreateFromH264ParameterSets(
                    allocator: nil, parameterSetCount: 2,
                    parameterSetPointers: &params, parameterSetSizes: &sizes,
                    nalUnitHeaderLength: 4, formatDescriptionOut: &desc
                )
            }
        }
        guard let desc else { return }
        self.formatDescription = desc
    }
}

/// A synchronous consumer of compressed H.264 keyframes.
///
/// The decoder calls these methods on the main actor. Keep them short and retain the sample buffer
/// if processing continues after the callback returns.
public protocol Keyframes {
    /// Whether to build samples even with no attached display. A visible display can still cause
    /// keyframe callbacks when this is false.
    var isEnabled: Bool { get }
    /// Discards samples and invalidates any pending work from the previous stream.
    func reset()
    /// Receives a compressed keyframe, its zero-based sequence among submitted pictures and the
    /// decoder’s local receipt time. The sequence restarts on reset.
    func accept(_ buffer: CMSampleBuffer, sequence: UInt64, received: Date)
}

/// A keyframe consumer that performs no work. Use the decoder’s parameterless initializer for
/// ordinary playback.
public struct DisplayOnly: Keyframes {
    /// Creates a consumer that ignores keyframes.
    public init() {}
    /// Always false so offscreen pictures can be discarded.
    public var isEnabled: Bool { false }
    /// Has no stored samples to clear.
    public func reset() {}
    /// Discards the sample without retaining it.
    public func accept(_ buffer: CMSampleBuffer, sequence: UInt64, received: Date) {}
}


public extension VideoDecoder where Sink == DisplayOnly {
    /// Creates a display-only decoder with a five-second stall timeout.
    convenience init() { self.init(sink: DisplayOnly()) }
}
