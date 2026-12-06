import ArgumentParser
import Foundation
import WendyE2ETesting

#if os(macOS)
    import Darwin
#elseif os(Linux)
    import Glibc
#endif

struct ConnectionObservationCommand: AsyncParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "_observe-connections",
        shouldDisplay: false
    )

    @Flag var capability = false

    mutating func run() async throws {
        #if os(macOS) || os(Linux)
            if capability {
                print(WendyConnectionObservationOutcome.capability)
                return
            }
            let outcome: WendyConnectionObservationOutcome
            do {
                let bytes = try await Self.requestBytes()
                let request = try JSONDecoder().decode(
                    WendyConnectionObservationRequest.self,
                    from: bytes
                )
                outcome = await WendyConnectionObservationOutcome.executeOnHost(request)
            } catch {
                outcome = WendyConnectionObservationOutcome(failure: "invalidRequest")
            }
            var bytes = try JSONEncoder().encode(outcome)
            if bytes.count > WendyConnectionObservationOutcome.limit {
                bytes = try JSONEncoder().encode(
                    WendyConnectionObservationOutcome(failure: "invalidReply")
                )
            }
            try FileHandle.standardOutput.write(contentsOf: bytes)
        #else
            throw ValidationError("Connection observation requires a qualified POSIX CLI host.")
        #endif
    }
    #if os(macOS) || os(Linux)
        private static func requestBytes() async throws -> Data {
            let deadline = ContinuousClock.now.advanced(by: .seconds(5))
            var bytes = Data()
            while .now < deadline {
                var descriptor = pollfd(fd: STDIN_FILENO, events: Int16(POLLIN), revents: 0)
                let available = poll(&descriptor, 1, 0)
                if available < 0 && errno == EINTR { continue }
                guard available >= 0 else { throw WendyConnectionObservationFailure.invalidRequest }
                if available == 0 {
                    try await Task.sleep(for: .milliseconds(5))
                    continue
                }
                var buffer = [UInt8](repeating: 0, count: 16 * 1024)
                let count = read(STDIN_FILENO, &buffer, buffer.count)
                if count < 0 && errno == EINTR { continue }
                guard count >= 0, bytes.count + count <= WendyConnectionObservationOutcome.limit
                else {
                    throw WendyConnectionObservationFailure.invalidRequest
                }
                if count == 0 { return bytes }
                bytes.append(contentsOf: buffer.prefix(count))
            }
            throw WendyConnectionObservationFailure.invalidRequest
        }
    #endif

}
