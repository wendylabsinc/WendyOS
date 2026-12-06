import ArgumentParser
import Foundation

#if os(macOS)
    import Darwin
#elseif os(Linux)
    import Glibc
#endif

struct HTTPAppTCPProbe: ParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "http-app-tcp-probe",
        abstract: "Check a fixture port once from the HTTP app's CLI host."
    )

    enum Expectation: String, ExpressibleByArgument {
        case unused, ready, refused, denied
    }

    @Argument var expectation: Expectation
    @Argument var host: String
    @Argument var port: UInt16

    func run() throws {
        #if os(macOS) || os(Linux)
            var hints = addrinfo()
            hints.ai_family = AF_INET
            #if os(Linux)
                hints.ai_socktype = Int32(SOCK_STREAM.rawValue)
            #else
                hints.ai_socktype = SOCK_STREAM
            #endif
            hints.ai_flags = AI_NUMERICSERV
            var addresses: UnsafeMutablePointer<addrinfo>?
            let lookup = getaddrinfo(host, String(port), &hints, &addresses)
            guard lookup == 0, let addresses else {
                throw ValidationError(
                    "IPv4 lookup failed for \(host): \(String(cString: gai_strerror(lookup)))"
                )
            }
            defer { freeaddrinfo(addresses) }
            let address = addresses.pointee
            let fd = socket(AF_INET, address.ai_socktype, address.ai_protocol)
            guard fd >= 0 else { throw ValidationError("socket errno \(errno)") }
            defer { _ = close(fd) }
            guard fcntl(fd, F_SETFL, O_NONBLOCK) == 0 else {
                throw ValidationError("fcntl errno \(errno)")
            }
            let milliseconds = expectation == .ready ? 200 : 2000
            let deadline = ContinuousClock.now + .milliseconds(milliseconds)
            var code: Int32 = 0
            if connect(fd, address.ai_addr, address.ai_addrlen) != 0 {
                code = errno
                if code == EINPROGRESS || code == EINTR {
                    code = try completion(fd, before: deadline)
                }
            }
            let accepted: Bool
            switch expectation {
            case .ready: accepted = code == 0
            case .unused: accepted = code != 0
            case .refused: accepted = code == ECONNREFUSED
            case .denied: accepted = code == EPERM
            }
            guard accepted else {
                let reason: String
                switch expectation {
                case .ready: reason = "CLI claimed readiness before declared TCP probe passed"
                case .unused: reason = "fixture port already in use"
                case .refused: reason = "stopped endpoint did not return ECONNREFUSED"
                case .denied: reason = "sandbox did not deny TCP connection with EPERM"
                }
                throw ValidationError("\(reason): \(host):\(port), connect errno \(code)")
            }
            print(
                "IPv4 \(host):\(port) \(expectation.rawValue) connect errno \(code), timeout \(milliseconds)ms"
            )
        #else
            throw ValidationError("Native HTTP app TCP probing requires a POSIX CLI host")
        #endif
    }

    #if os(macOS) || os(Linux)
        // Interrupted polls continue the same connection and retain the original deadline.
        private func completion(
            _ fd: Int32,
            before deadline: ContinuousClock.Instant
        ) throws -> Int32 {
            var interest = pollfd(fd: fd, events: Int16(POLLOUT), revents: 0)
            while true {
                let remaining = ContinuousClock.now.duration(to: deadline)
                guard remaining > .zero else { return ETIMEDOUT }
                let (seconds, attoseconds) = remaining.components
                let ms =
                    seconds * 1000 + (attoseconds + 999_999_999_999_999) / 1_000_000_000_000_000
                let observed = poll(&interest, 1, Int32(ms))
                if observed == 0 { return ETIMEDOUT }
                if observed < 0 && errno == EINTR { continue }
                guard observed > 0 else { throw ValidationError("poll errno \(errno)") }
                var code: Int32 = 0
                var size = socklen_t(MemoryLayout<Int32>.size)
                guard getsockopt(fd, SOL_SOCKET, SO_ERROR, &code, &size) == 0 else {
                    throw ValidationError("SO_ERROR errno \(errno)")
                }
                return code
            }
        }
    #endif
}
