#if os(Linux)
    import Foundation
    import Glibc
    import Testing
    import WendyE2ETesting

    struct ApplicationRecordingStore {
        let episodes: URL
        let managed: URL
        let journal: URL
        let sockets: URL
        let archive: ApplicationRecordingArchive
        let work: URL

        init(cli: WendyE2ESession, app: String) async throws {
            let run = URL(fileURLWithPath: try #require(WendyE2EEnvironment.runDirectory))
                .resolvingSymlinksInPath()
            let id = String(app.dropFirst("e2e-src-".count))
            guard let uuid = UUID(uuidString: id), app == "e2e-src-" + uuid.uuidString.lowercased()
            else {
                throw RecordingStoreError("Invalid fixture app ID")
            }
            let hashes = try await cli.sh(
                "set -e; printf '%s\\0\\0samples' \(app) | sha256sum; printf '%s' \(app) | sha256sum"
            ) { result in
                try result.requireSuccess()
                return result.stdout.split(separator: "\n").map { String($0.prefix(64)) }
            }
            guard hashes.count == 2,
                hashes.allSatisfy({ $0.count == 64 && $0.allSatisfy(\.isHexDigit) })
            else {
                throw RecordingStoreError("Could not derive the recording store keys")
            }
            managed = run.appendingPathComponent("managed-agent")
            episodes = managed.appendingPathComponent("config/episodes")
            journal = episodes.appendingPathComponent(".recordings/").appendingPathComponent(
                hashes[0]
            )
            sockets = URL(fileURLWithPath: "/var/lib/wendy/app-data").appendingPathComponent(
                String(hashes[1].prefix(32))
            )
            archive = ApplicationRecordingArchive(
                directory: run.appendingPathComponent("recording-exports/" + app)
            )
            work = URL(fileURLWithPath: try #require(cli.workingDirectory)).appendingPathComponent(
                app
            )
        }

        /// Check the running Agent and the Docker socket peer immediately before observing or changing their files.
        func requireOwner() throws {
            let pid = try #require(
                Int32(try MediaEpisodeFixture.text(managed.appendingPathComponent("pid").path))
            )
            guard pid > 1, episodes.resolvingSymlinksInPath().path == episodes.path,
                try ApplicationRecordingArchive.type(of: episodes) == .typeDirectory,
                try MediaEpisodeFixture.args("/proc/\(pid)/environ").contains(
                    "WENDY_DATA_DIR=" + episodes.path
                )
            else { throw RecordingStoreError("Agent does not own the expected episode store") }
            let fd = socket(AF_UNIX, Int32(SOCK_STREAM.rawValue), 0)
            guard fd >= 0 else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
            defer { _ = close(fd) }
            var address = sockaddr_un()
            address.sun_family = sa_family_t(AF_UNIX)
            withUnsafeMutableBytes(of: &address.sun_path) {
                $0.copyBytes(from: "/var/run/docker.sock".utf8)
            }
            let connected = withUnsafePointer(to: &address) {
                $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                    connect(fd, $0, socklen_t(MemoryLayout<sockaddr_un>.size))
                }
            }
            guard connected == 0 else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
            // Linux SO_PEERCRED returns a pid_t, uid_t and gid_t.
            var credentials = [Int32](repeating: 0, count: 3)
            var size = socklen_t(3 * MemoryLayout<Int32>.size)
            let received = credentials.withUnsafeMutableBytes {
                getsockopt(fd, SOL_SOCKET, SO_PEERCRED, $0.baseAddress, &size)
            }
            guard received == 0, size == 12, credentials[0] > 1,
                try MediaEpisodeFixture.sameFile(
                    "/proc/self/ns/mnt",
                    "/proc/\(credentials[0])/ns/mnt"
                )
            else { throw RecordingStoreError("Docker peer is outside the fixture mount namespace") }
        }

        func requireAbsentSockets() throws {
            guard try ApplicationRecordingArchive.type(of: sockets) == nil,
                journal.resolvingSymlinksInPath().path == journal.path,
                sockets.resolvingSymlinksInPath().path == sockets.path
            else {
                throw RecordingStoreError(
                    "App sockets are present or a recording path is redirected"
                )
            }
        }
    }
#endif
