import Foundation
import WendyE2ETesting

#if os(macOS)
    import Darwin
#elseif os(Linux)
    #if canImport(CDispatch)
        import CDispatch
    #endif
    import CoreFoundation
    import Glibc
#endif

extension ROS2PerceptionProject {
    static func restore(_ cli: WendyE2ESession, app: String) async throws {
        guard let work = cli.workingDirectory,
            app.wholeMatch(of: /e2e-ros-[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}/) != nil
        else { throw CocoaError(.fileReadInvalidFileName) }
        let art = URL(fileURLWithPath: work).appendingPathComponent(app + "/perception")
        guard
            FileManager.default.fileExists(atPath: art.appendingPathComponent("binding.json").path)
        else { return }
        _ = try await loopback(cli, arguments: ["restore", art.path], timeout: 90)
        let baseline = art.appendingPathComponent("initial-bags.json")
        guard FileManager.default.fileExists(atPath: baseline.path) else { return }
        let initial = try bagRows(Data(contentsOf: baseline))
        let before = try bagRows(await listBags(cli)).filter { $0["name"] as? String != app }
        guard (before as NSArray).isEqual(to: initial) else {
            throw CocoaError(.fileReadCorruptFile)
        }
        try archiveOriginal(
            app,
            in: URL(fileURLWithPath: "/var/wendy/ros2-bags"),
            art: art,
            initial: initial
        )
        let after = try bagRows(await listBags(cli))
        guard (after as NSArray).isEqual(to: initial) else {
            throw CocoaError(.fileReadCorruptFile)
        }
    }

    /// The copied device original also preserves a partial recording when the test body fails.
    static func archiveOriginal(
        _ app: String,
        in store: URL,
        art: URL,
        initial: [[String: Any]]
    ) throws {
        #if os(macOS) || os(Linux)
            let fm = FileManager.default
            let source = store.appendingPathComponent(app)
            var directory: ObjCBool = false
            guard fm.fileExists(atPath: source.path, isDirectory: &directory) else { return }
            guard directory.boolValue, let resolved = realpath(source.path, nil) else {
                throw CocoaError(.fileReadInvalidFileName)
            }
            defer { free(resolved) }
            guard String(cString: resolved) == source.path,
                !initial.contains(where: { $0["name"] as? String == app })
            else {
                throw CocoaError(.fileReadInvalidFileName)
            }
            let files = try fm.contentsOfDirectory(at: source, includingPropertiesForKeys: nil)
            let prefix = app + "_"
            func regular(_ file: URL) throws -> stat {
                var st = stat()
                guard lstat(file.path, &st) == 0 else {
                    throw POSIXError(.init(rawValue: errno) ?? .EIO)
                }
                #if os(Linux)
                    guard st.st_mode & Glibc.S_IFMT == Glibc.S_IFREG else {
                        throw CocoaError(.fileReadInvalidFileName)
                    }
                #else
                    guard st.st_mode & S_IFMT == S_IFREG else {
                        throw CocoaError(.fileReadInvalidFileName)
                    }
                #endif
                return st
            }
            let identities = try files.map { file in
                let name = file.lastPathComponent
                guard
                    name == "metadata.yaml"
                        || name.hasPrefix(prefix)
                            && name.dropFirst(prefix.count).wholeMatch(
                                of: /\d+\.db3(-shm|-wal|-journal)?/
                            ) != nil
                else { throw CocoaError(.fileReadInvalidFileName) }
                return try regular(file)
            }
            let backup = art.appendingPathComponent("device-original")
            try fm.copyItem(at: source, to: backup)
            for (file, expected) in zip(files, identities) {
                let current = try regular(file)
                let copy = backup.appendingPathComponent(file.lastPathComponent)
                _ = try regular(copy)
                guard current.st_dev == expected.st_dev, current.st_ino == expected.st_ino,
                    fm.contentsEqual(atPath: file.path, andPath: copy.path)
                else { throw CocoaError(.fileReadCorruptFile) }
            }
            for file in files {
                guard unlink(file.path) == 0 else {
                    throw POSIXError(.init(rawValue: errno) ?? .EIO)
                }
            }
            guard rmdir(source.path) == 0 else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
        #else
            throw CocoaError(.featureUnsupported)
        #endif
    }
}
