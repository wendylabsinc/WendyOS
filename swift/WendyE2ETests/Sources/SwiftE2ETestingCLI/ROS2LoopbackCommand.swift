import ArgumentParser
import Foundation
import WendyE2ETesting

#if os(Linux)
    #if canImport(CDispatch)
        import CDispatch
    #endif
    import CameraDevice
    import Glibc
#endif

struct ROS2LoopbackCommand: ParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "ros-loopback",
        abstract: "Read the owned ROS perception camera fixture.",
        subcommands: [Admit.self, Query.self]
    )

    struct Admit: ParsableCommand {
        func run() throws {
            #if os(Linux)
                let owner = try ROS2LoopbackOwner()
                let files = FileManager.default
                guard
                    try files.contentsOfDirectory(atPath: ROS2LoopbackOwner.videoClass) == [
                        "video63"
                    ],
                    try files.contentsOfDirectory(atPath: "/dev").filter({ $0.hasPrefix("video") })
                        == ["video63"]
                else { throw ValidationError("Occupied video inventory") }
                try FileHandle.standardOutput.write(contentsOf: owner.bytes)
            #else
                throw ValidationError("The ROS loopback fixture requires Linux")
            #endif
        }
    }

    struct Query: ParsableCommand {
        @Argument var binding: String
        @Argument var number: Int
        @Argument var topic: String

        func run() throws {
            #if os(Linux)
                let owner = try ROS2LoopbackOwner()
                let saved = try WendyFixtureJSON.object(
                    Data(contentsOf: URL(fileURLWithPath: binding))
                )
                guard (saved as NSDictionary).isEqual(to: owner.binding) else {
                    throw ValidationError("Camera owner changed")
                }
                let identity = try owner.query(number: number, label: "ROS 2 " + topic)
                try FileHandle.standardOutput.write(contentsOf: JSONEncoder().encode(identity))
            #else
                throw ValidationError("The ROS loopback fixture requires Linux")
            #endif
        }
    }
}

#if os(Linux)
    private struct ROS2LoopbackOwner {
        static let videoClass = "/sys/class/video4linux"
        static let controlPath = "/dev/v4l2loopback"
        let bytes: Data
        let binding: [String: Any]
        let control: Device

        struct Device: Codable, Equatable {
            let dev: String
            let device, inode: UInt64
            let sysPath: String

            init(path: String, sys: String, major: UInt32) throws {
                var st = stat()
                guard lstat(path, &st) == 0, st.st_mode & Glibc.S_IFMT == Glibc.S_IFCHR,
                    st.st_uid == 0, wendy_camera_major(UInt64(st.st_rdev)) == major
                else { throw ValidationError("Foreign character device: " + path) }
                dev = String(major) + ":" + String(wendy_camera_minor(UInt64(st.st_rdev)))
                device = UInt64(st.st_dev)
                inode = UInt64(st.st_ino)
                sysPath = try canonical(sys)
                guard try text(sys + "/dev") == dev,
                    try canonical("/sys/dev/char/" + dev) == sysPath
                else {
                    throw ValidationError("Foreign sysfs device: " + path)
                }
            }

            func matchesDescriptor(_ st: stat) -> Bool {
                UInt64(st.st_dev) == device && UInt64(st.st_ino) == inode
                    && String(wendy_camera_major(UInt64(st.st_rdev))) + ":"
                        + String(wendy_camera_minor(UInt64(st.st_rdev))) == dev
            }

            func matchesJournal(_ value: Any?) throws -> Bool {
                let expected = try WendyFixtureJSON.object(JSONEncoder().encode(self))
                return (value as? NSDictionary)?.isEqual(to: expected) == true
            }
        }

        init() throws {
            let directory = "/root/wendy-camera-0001/attempt"
            let owner = directory + "/camera-owner.json"
            let devices = directory + "/devices"
            for path in [directory, devices, owner] {
                var st = stat()
                guard try Self.canonical(path) == path, lstat(path, &st) == 0,
                    st.st_uid == 0, st.st_mode & 0o022 == 0
                else { throw ValidationError("Untrusted camera receipt: " + path) }
            }
            bytes = try Data(contentsOf: URL(fileURLWithPath: owner))
            binding = try WendyFixtureJSON.object(bytes)
            let journal = try WendyFixtureJSON.object(
                Data(contentsOf: URL(fileURLWithPath: devices))
            )
            let sentinel = Self.videoClass + "/video63"
            guard let label = binding["label"] as? String,
                label.wholeMatch(of: /WdyCam[0-9a-f]{8}/) != nil,
                try Self.text(sentinel + "/name") == label,
                try Self.text("/proc/sys/kernel/random/boot_id") == binding["boot"] as? String,
                binding["moduleSHA256"] as? String
                    == "ea0cfa81ed5b3b823b3388b8134a6cef15838a094b0281df13ae9bc96fa39b47",
                try Self.text("/sys/module/v4l2loopback/version") == "0.15.4",
                try Self.text("/sys/module/v4l2loopback/srcversion") == "97065D78C499108810AE537"
            else { throw ValidationError("Wrong camera module owner, boot or sentinel") }
            let video = try Device(path: "/dev/video63", sys: sentinel, major: 81)
            control = try Device(
                path: Self.controlPath,
                sys: "/sys/class/misc/v4l2loopback",
                major: 10
            )
            guard try video.matchesJournal(journal["video"]),
                try control.matchesJournal(journal["control"])
            else { throw ValidationError("Camera device journal changed") }
        }

        func query(number: Int, label: String) throws -> Device {
            var bytes = try ROS2LoopbackQuery.request(number: number)
            let fd = open(Self.controlPath, O_RDWR | O_NOFOLLOW | O_CLOEXEC)
            guard fd >= 0 else { throw Self.systemError() }
            defer { _ = close(fd) }
            var st = stat()
            guard fstat(fd, &st) == 0, control.matchesDescriptor(st) else {
                throw ValidationError("Loopback control descriptor changed")
            }
            var version: UInt32 = 0
            guard wendy_loopback_version(fd, &version) == 0 else { throw Self.systemError() }
            guard version == 0x000f04 else {
                throw ValidationError("Unexpected loopback control ABI")
            }
            guard
                bytes.withUnsafeMutableBufferPointer({ wendy_loopback_query(fd, $0.baseAddress!) })
                    == 0
            else { throw Self.systemError() }
            let node = "/video" + String(number)
            let sys = Self.videoClass + node
            try ROS2LoopbackQuery.check(
                bytes,
                number: number,
                label: label,
                sysfsLabel: Self.text(sys + "/name")
            )
            return try Device(path: "/dev" + node, sys: sys, major: 81)
        }

        static func canonical(_ path: String) throws -> String {
            guard let name = realpath(path, nil) else { throw systemError() }
            defer { free(name) }
            return String(cString: name)
        }

        static func text(_ path: String) throws -> String {
            let file = try FileHandle(forReadingFrom: URL(fileURLWithPath: path))
            defer { try? file.close() }
            return String(decoding: try file.readToEnd() ?? Data(), as: UTF8.self)
                .trimmingCharacters(in: .whitespacesAndNewlines)
        }

        static func systemError() -> POSIXError { POSIXError(.init(rawValue: errno) ?? .EIO) }
    }
#endif
