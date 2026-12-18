import Foundation
import SwiftProtobuf
#if os(Linux)
import Glibc
#else
import Darwin
#endif

// Wendy Data's existing framed application-event protocol. Acceptance means
// buffered/recorded locally, not a sealed episode or a successful Cloud upload.
struct ThermalRecording: Sendable {
    let campaign: String
    let socketPath: String

    static func configured(_ env: [String: String] = ProcessInfo.processInfo.environment) throws -> ThermalRecording? {
        guard let name = env["THERMAL_RECORDING_CAMPAIGN"], !name.isEmpty else { return nil }
        guard name.range(of: "^[A-Za-z0-9_.-]{1,128}$", options: .regularExpression) != nil,
              let path = env["WENDY_DATA_SOCKET"], !path.isEmpty else {
            throw MonitorError("Recording needs a campaign name and WENDY_DATA_SOCKET (episode-write entitlement)")
        }
        return ThermalRecording(campaign: name, socketPath: path)
    }

    func payload(_ request: NotificationRequest) throws -> Data {
        #if os(Linux)
        var stamp = timespec()
        guard clock_gettime(CLOCK_BOOTTIME, &stamp) == 0 else { throw MonitorError("Cannot read the device boot clock") }
        let bootID = try String(contentsOfFile: "/proc/sys/kernel/random/boot_id", encoding: .utf8).trimmingCharacters(in: .whitespacesAndNewlines)
        let nanos = Int64(stamp.tv_sec) * 1_000_000_000 + Int64(stamp.tv_nsec)
        return try payload(request, bootID: bootID, boottimeNanos: nanos)
        #else
        throw MonitorError("Wendy Data recording requires Linux CLOCK_BOOTTIME")
        #endif
    }

    func payload(_ request: NotificationRequest, bootID: String, boottimeNanos: Int64) throws -> Data {
        guard UUID(uuidString: bootID) != nil, boottimeNanos > 0,
              var attributes = try JSONSerialization.jsonObject(with: request.metadata.jsonUTF8Data()) as? [String: Any] else {
            throw MonitorError("Invalid recording clock or event metadata")
        }
        attributes["notification_id"] = request.notificationID
        attributes["recording_campaign"] = campaign
        return try JSONSerialization.data(withJSONObject: [
            "version": 1, "type": "event", "name": "thermal_threshold_exceeded",
            "boot_id": bootID, "client_boottime_nanos": boottimeNanos, "attributes": attributes,
        ])
    }

    func send(_ payload: Data) throws -> String {
        try Self.sendEvent(payload, path: socketPath)
    }

    private static func sendEvent(_ payload: Data, path: String) throws -> String {
        #if os(Linux)
        let fd = socket(AF_UNIX, Int32(SOCK_STREAM.rawValue), 0)
        #else
        let fd = socket(AF_UNIX, SOCK_STREAM, 0)
        #endif
        guard fd >= 0 else { throw MonitorError("Cannot open recording socket") }
        defer { _ = close(fd) }
        var timeout = timeval(tv_sec: 3, tv_usec: 0)
        _ = setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &timeout, socklen_t(MemoryLayout<timeval>.size))
        _ = setsockopt(fd, SOL_SOCKET, SO_SNDTIMEO, &timeout, socklen_t(MemoryLayout<timeval>.size))
        var address = sockaddr_un()
        address.sun_family = sa_family_t(AF_UNIX)
        let bytes = Array(path.utf8CString)
        guard bytes.count <= MemoryLayout.size(ofValue: address.sun_path) else { throw MonitorError("Recording socket path is too long") }
        withUnsafeMutableBytes(of: &address.sun_path) { destination in
            bytes.withUnsafeBytes { destination.copyBytes(from: $0) }
        }
        let connected = withUnsafePointer(to: &address) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { connect(fd, $0, socklen_t(MemoryLayout<sockaddr_un>.size)) }
        }
        guard connected == 0 else { throw MonitorError("Cannot connect to recording socket: \(errno)") }
        guard !payload.isEmpty, payload.count <= 65536 else { throw MonitorError("Invalid recording event size") }
        var size = UInt32(payload.count).bigEndian
        var frame = withUnsafeBytes(of: &size) { Data($0) }
        frame.append(payload)
        try frame.withUnsafeBytes { bytes in
            var offset = 0
            while offset < bytes.count {
                #if os(Linux)
                let n = Glibc.send(fd, bytes.baseAddress!.advanced(by: offset), bytes.count - offset, Int32(MSG_NOSIGNAL))
                #else
                let n = Darwin.send(fd, bytes.baseAddress!.advanced(by: offset), bytes.count - offset, 0)
                #endif
                if n < 0 && errno == EINTR { continue }
                guard n > 0 else { throw MonitorError("Recording event write failed") }
                offset += n
            }
        }
        func readExactly(_ count: Int) throws -> Data {
            var bytes = [UInt8](repeating: 0, count: count)
            try bytes.withUnsafeMutableBytes { buffer in
                var offset = 0
                while offset < count {
                    let n = recv(fd, buffer.baseAddress!.advanced(by: offset), count - offset, 0)
                    if n < 0 && errno == EINTR { continue }
                    guard n > 0 else { throw MonitorError("Recording event acknowledgement unavailable") }
                    offset += n
                }
            }
            return Data(bytes)
        }
        let header = try readExactly(4)
        let count = header.reduce(0) { ($0 << 8) | Int($1) }
        guard count > 0, count <= 65536 else { throw MonitorError("Invalid recording acknowledgement") }
        let ack = try JSONSerialization.jsonObject(with: readExactly(count)) as? [String: Any]
        guard let state = ack?["state"] as? String, ["buffered", "recorded"].contains(state) else {
            throw MonitorError("Recording rejected: \(ack?["error"] ?? "unknown error")")
        }
        return state
    }
}

/// One local event attempt per excursion, independent of notification retries.
/// The legacy event socket has no deduplication contract: an uncertain ACK must
/// not cause a second trigger. Failure is explicit; notification delivery continues.
actor RecordingQueue {
    private let recording: ThermalRecording
    private var pending: [(String, Data)] = []
    init(_ recording: ThermalRecording) { self.recording = recording }

    func enqueue(_ request: NotificationRequest) {
        do {
            guard pending.count < 64 else { throw MonitorError("Recording event queue is full") }
            pending.append((request.notificationID, try recording.payload(request)))
        } catch { log("Recording event not queued: \(request.notificationID): \(error)") }
    }

    func run() async throws {
        while !Task.isCancelled {
            if !pending.isEmpty {
                let (id, payload) = pending.removeFirst()
                let recording = self.recording
                do {
                    let state = try await Task.detached { try recording.send(payload) }.value
                    log("Recording event \(id): \(state). Episode finalization is not yet verified.")
                } catch { log("Recording event \(id) failed or acknowledgement uncertain: \(error)") }
            } else { try await Task.sleep(for: .milliseconds(50)) }
        }
    }
}
