import ArgumentParser
import Foundation
import WendyE2ETesting

#if os(Linux)
    #if canImport(CDispatch)
        import CDispatch
    #endif
    import CameraDevice
    import CoreFoundation
    import Glibc
#endif

struct V4L2FeedCommand: ParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "v4l2-feed",
        abstract: "Exercise the owned virtual camera fixture."
    )
    enum Mode: String, ExpressibleByArgument {
        case phased = "phase-feed"
        case inspect
        case probe = "native-probe"
    }
    @Argument var mode: Mode
    @Argument var label: String
    @Argument var inode: UInt64
    @Argument var device: UInt64

    func run() throws {
        #if os(Linux)
            _ = alarm(mode == .phased ? 140 : 5)
            defer { _ = alarm(0) }
            let fd = try openNode()
            defer { _ = close(fd) }
            switch mode {
            case .phased: try feed(fd)
            case .inspect: try inspect(fd)
            case .probe: try probe(fd)
            }
        #else
            throw ValidationError("The V4L2 fixture requires the dedicated arm64 Linux guest.")
        #endif
    }

    struct Phases {
        private(set) var phase = 0
        private(set) var toggle = 0
        mutating func advance(_ byte: UInt8) throws {
            guard phase < 3, byte == UInt8(ascii: "1") + UInt8(phase) else {
                throw ValidationError("Unexpected V4L2 phase transition")
            }
            phase += 1
            toggle = 0
        }
        mutating func wroteFrame() { toggle ^= 1 }
        func end() throws {
            guard phase == 3 else {
                throw ValidationError("Writer ended before the last requested phase")
            }
        }
    }

    #if os(Linux)
        private static let yuyv: UInt32 = 0x5659_5559
        private func systemError() -> POSIXError { POSIXError(.init(rawValue: errno) ?? .EIO) }
        private func openNode() throws -> Int32 {
            var host = utsname()
            guard uname(&host) == 0 else { throw systemError() }
            func field<T>(_ value: inout T) -> String {
                withUnsafeBytes(of: &value) {
                    String(decoding: $0.prefix(while: { $0 != 0 }), as: UTF8.self)
                }
            }
            guard field(&host.nodename) == "lima-e2e-coverage-runtime",
                field(&host.release) == "6.8.0-151-generic",
                field(&host.machine) == "aarch64", label.wholeMatch(of: /WdyCam[0-9a-f]{8}/) != nil
            else { throw ValidationError("Unexpected camera guest or owner label") }
            let sys = "/sys/class/video4linux/video63"
            func text(_ path: String) throws -> String {
                let f = try FileHandle(forReadingFrom: URL(fileURLWithPath: path))
                defer { try? f.close() }
                return String(decoding: try f.readToEnd() ?? Data(), as: UTF8.self)
                    .trimmingCharacters(in: .whitespacesAndNewlines)
            }
            var st = stat()
            guard try text("/sys/module/v4l2loopback/version") == "0.15.4",
                try FileManager.default.contentsOfDirectory(atPath: "/sys/class/video4linux") == [
                    "video63"
                ],
                try text(sys + "/name") == label, lstat("/dev/video63", &st) == 0,
                st.st_mode & Glibc.S_IFMT == Glibc.S_IFCHR, UInt64(st.st_ino) == inode,
                UInt64(st.st_rdev) == device,
                wendy_camera_major(device) == 81
            else { throw ValidationError("Virtual camera identity changed") }
            let numbers = "81:" + String(wendy_camera_minor(device))
            guard try text(sys + "/dev") == numbers,
                try ManagedAgentRuntime.sameFile(sys, "/sys/dev/char/" + numbers)
            else {
                throw ValidationError("Foreign V4L2 sysfs device")
            }
            let flags =
                switch mode {
                case .phased: O_WRONLY
                case .inspect: O_RDONLY
                case .probe: O_RDWR
                }
            let fd = wendy_open_camera_flags(label, inode, device, flags)
            guard fd >= 0 else { throw systemError() }
            return fd
        }

        private func emit(_ json: String) throws {
            try FileHandle.standardOutput.write(contentsOf: Data((json + "\n").utf8))
        }

        private func inspect(_ fd: Int32) throws {
            var formats: [UInt32] = []
            for index in 0..<65 {
                var format: UInt32 = 0
                if wendy_camera_format(fd, UInt32(index), &format) != 0 {
                    guard errno == EINVAL else { throw systemError() }
                    break
                }
                formats.append(format)
            }
            guard formats == [Self.yuyv] else {
                throw ValidationError("Unexpected V4L2 formats: \(formats)")
            }
            var kind: UInt32 = 0
            var width: UInt32 = 0
            var height: UInt32 = 0
            guard wendy_camera_size(fd, Self.yuyv, &kind, &width, &height) == 0 else {
                throw systemError()
            }
            guard kind == 1, width == 320, height == 240 else {
                throw ValidationError("Expected discrete 320x240 YUYV")
            }
            try emit(#"{"fourcc":"YUYV","width":320,"height":240,"discrete":true}"#)
        }

        private func probe(_ fd: Int32) throws {
            var f = wendy_camera_pixels()
            if wendy_camera_h264_probe(fd, &f) < 0 {
                guard errno == EINVAL else { throw systemError() }
                try emit(#"{"nativeH264S_FMT":"EINVAL"}"#)
            } else {
                guard f.width == 320, f.height == 240, f.fourcc == Self.yuyv, f.field == 1,
                    f.stride == 640, f.size == 153600
                else {
                    throw ValidationError("H.264 probe changed the writer layout")
                }
                try emit(#"{"nativeH264S_FMT":"normalized to YUYV"}"#)
            }
        }

        private func feed(_ fd: Int32) throws {
            let frames = (0..<4).map { phase in
                (0..<2).map { WendyV4L2Pattern.rawPattern(phase, $0) }
            }
            var phases = Phases()
            var ready = false
            var due = ContinuousClock.now
            while true {
                let delay = ContinuousClock.now.duration(to: due).components
                let milliseconds = max(
                    0,
                    delay.seconds * 1000 + (delay.attoseconds + 999_999_999_999_999)
                        / 1_000_000_000_000_000
                )
                var input = pollfd(fd: STDIN_FILENO, events: Int16(POLLIN), revents: 0)
                let result = poll(&input, 1, Int32(milliseconds))
                if result < 0 {
                    if errno == EINTR { continue }
                    throw systemError()
                }
                if result > 0 {
                    var byte: UInt8 = 0
                    let count = read(STDIN_FILENO, &byte, 1)
                    if count < 0 && errno == EINTR { continue }
                    if count == 0 {
                        try phases.end()
                        return
                    }
                    guard count == 1 else { throw systemError() }
                    try phases.advance(byte)
                }
                if ContinuousClock.now >= due {
                    let frame = frames[phases.phase][phases.toggle]
                    let sent = frame.withUnsafeBytes { Glibc.write(fd, $0.baseAddress, $0.count) }
                    guard sent == 153600 else {
                        throw ValidationError("Short V4L2 frame write: \(sent)")
                    }
                    phases.wroteFrame()
                    if !ready {
                        try emit(#"{"firstWrite":153600}"#)
                        ready = true
                    }
                    due = .now + .milliseconds(100)
                }
            }
        }
    #endif
}
