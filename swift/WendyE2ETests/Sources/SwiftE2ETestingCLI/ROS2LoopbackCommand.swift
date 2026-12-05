import ArgumentParser
import Foundation
import WendyE2ETesting

#if os(Linux)
    #if canImport(CDispatch)
        import CDispatch
    #endif
    import CameraDevice
    import Glibc
    import Subprocess
#endif

struct ROS2LoopbackCommand: ParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "ros-loopback",
        abstract: "Read the owned ROS perception camera fixture.",
        subcommands: [Admit.self, Query.self, Restore.self]
    )

    struct Admit: ParsableCommand {
        func run() throws {
            #if os(Linux)
                let owner = try ROS2LoopbackOwner()
                try ROS2LoopbackOwner.requireVacant()
                try FileHandle.standardOutput.write(contentsOf: owner.bytes)
            #else
                throw ValidationError("The ROS loopback fixture requires Linux")
            #endif
        }
    }

    struct Restore: AsyncParsableCommand {
        @Argument var directory: String

        func run() async throws {
            #if os(Linux)
                let art = URL(fileURLWithPath: directory)
                let app = art.deletingLastPathComponent().lastPathComponent
                guard art.lastPathComponent == "perception",
                    app.wholeMatch(of: /e2e-ros-[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}/) != nil
                else { throw ValidationError("Unexpected perception workspace") }
                try ManagedAgentRuntime.requirePrivateContainerd()
                func inventory(_ args: [String]) async throws -> String {
                    let result = try await Subprocess.run(
                        .name("ctr"),
                        arguments: Arguments(
                            ["--address", "/run/containerd/containerd.sock", "-n", "default"] + args
                        ),
                        output: BytesOutput.bytes(limit: 1_048_576),
                        error: BytesOutput.bytes(limit: 65536)
                    )
                    guard result.terminationStatus.isSuccess else {
                        throw ValidationError(
                            "ctr " + args.joined(separator: " ") + ": "
                                + String(decoding: result.standardError, as: UTF8.self)
                        )
                    }
                    guard let text = String(validating: result.standardOutput, as: UTF8.self) else {
                        throw ValidationError("Invalid containerd inventory")
                    }
                    return text.trimmingCharacters(in: .whitespacesAndNewlines)
                }
                guard try await inventory(["containers", "ls", "-q"]).isEmpty,
                    try await inventory(["tasks", "ls"]).split(whereSeparator: \.isNewline).count
                        == 1
                else {
                    throw ValidationError(
                        "Private runtime still occupied; preserve video node and bag"
                    )
                }
                let owner = try ROS2LoopbackOwner()
                try owner.checkBinding(art.appendingPathComponent("binding.json"))
                let removed = try owner.restore(
                    art,
                    label: "ROS 2 /p" + app.suffix(12) + "/image_raw"
                )
                print(
                    removed.map { "Removed owned /dev/video" + String($0) }
                        ?? "Verified vacant video inventory"
                )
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
                try owner.checkBinding(URL(fileURLWithPath: binding))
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

        static func requireVacant() throws {
            let files = FileManager.default
            guard
                try files.contentsOfDirectory(atPath: ROS2LoopbackOwner.videoClass) == [
                    "video63"
                ],
                try files.contentsOfDirectory(atPath: "/dev").filter({ $0.hasPrefix("video") })
                    == ["video63"]
            else { throw ValidationError("Occupied video inventory") }
        }

        func checkBinding(_ file: URL) throws {
            let saved = try WendyFixtureJSON.object(Data(contentsOf: file))
            guard (saved as NSDictionary).isEqual(to: binding) else {
                throw ValidationError("Camera owner changed")
            }
        }

        func query(number: Int, label: String) throws -> Device {
            try withControl { try query($0, number: number, label: label) }
        }

        func restore(_ art: URL, label: String) throws -> Int? {
            try withControl { fd in
                let nodes = try FileManager.default.contentsOfDirectory(atPath: Self.videoClass)
                    .filter { $0 != "video63" }
                var removed: Int?
                if !nodes.isEmpty {
                    guard nodes.count == 1, let match = nodes[0].wholeMatch(of: /video(1[0-9]{2})/),
                        let number = Int(match.1), (128...199).contains(number)
                    else { throw ValidationError("Foreign video device inventory") }
                    let node = try query(fd, number: number, label: label)
                    let saved = art.appendingPathComponent("video-node.json")
                    if try Self.exists(saved.path) {
                        let journal = try WendyFixtureJSON.object(Data(contentsOf: saved))
                        guard try node.matchesJournal(journal) else {
                            throw ValidationError("Dynamic device replaced")
                        }
                    }
                    guard try query(fd, number: number, label: label) == node else {
                        throw ValidationError("Dynamic device replaced before removal")
                    }
                    guard wendy_loopback_remove(fd, UInt32(number)) == 0 else {
                        throw Self.systemError()
                    }
                    let deadline = ContinuousClock.now + .seconds(5)
                    while try Self.exists("/dev/" + nodes[0])
                        || Self.exists(Self.videoClass + "/" + nodes[0])
                    {
                        guard ContinuousClock.now < deadline else {
                            throw ValidationError("Dynamic device did not disappear")
                        }
                        usleep(50_000)
                    }
                    removed = number
                }
                _ = try ROS2LoopbackOwner()
                try Self.requireVacant()
                return removed
            }
        }

        private static func exists(_ path: String) throws -> Bool {
            var st = stat()
            if lstat(path, &st) == 0 { return true }
            guard errno == ENOENT else { throw systemError() }
            return false
        }

        private func withControl<Result>(_ body: (Int32) throws -> Result) throws -> Result {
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
            return try body(fd)
        }

        private func query(_ fd: Int32, number: Int, label: String) throws -> Device {
            var bytes = try ROS2LoopbackQuery.request(number: number)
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
