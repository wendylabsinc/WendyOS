#if os(Linux)
    #if canImport(CDispatch)
        import CDispatch
    #endif
    import CoreFoundation
    import Foundation
    import Glibc
    import Testing
    import WendyE2ETesting

    struct IPCameraFixture {
        static let mac = "02:70:40:00:00:02"
        static let address = "192.0.2.2"
        static let root = "/run/wendy-e2e-ip-camera"
        let cli: WendyE2ESession
        let agent: Int32
        let owner: MediaJSON
        let intent: URL
        let binary: String
        let target: String

        private static func loginIntent(_ cli: WendyE2ESession) throws -> URL {
            URL(fileURLWithPath: try #require(cli.workingDirectory))
                .appendingPathComponent("ip-camera-login-id")
        }

        init(_ cli: WendyE2ESession) throws {
            self.cli = cli
            try mediaRequire(
                cli.machine.isLocal && cli.machine.os == .linux,
                "Expected local Linux camera suite"
            )
            agent = try MediaEpisodeFixture.managedMediaAgent()
            binary = try #require(WendyE2EEnvironment.cliBinDirectory) + "/wendy"
            target = try #require(WendyE2EEnvironment.deviceAddress)
            intent = try Self.loginIntent(cli)
            try Self.owned(Self.root, mode: S_IFDIR | 0o700)
            let path = Self.root + "/owner.json"
            try Self.owned(path, mode: S_IFREG | 0o600)
            owner = try MediaJSON.read(URL(fileURLWithPath: path))
            let group = try MediaEpisodeFixture.text("/proc/self/cgroup")
            try mediaRequire(
                group.wholeMatch(of: /0::\/c40-ipcam-measured-[0-9]{4}/) != nil
                    && owner["cgroup"].text == group
                    && MediaEpisodeFixture.text("/proc/\(agent)/cgroup") == group
                    && owner["boot"].text
                        == MediaEpisodeFixture.text("/proc/sys/kernel/random/boot_id"),
                "Foreign IP-camera fixture or managed Agent"
            )
            for kind in ["mnt", "pid", "net"] {
                let initial = try owner["initial"][kind].text
                let current = "/proc/self/ns/" + kind
                try mediaRequire(
                    initial.hasPrefix(kind + ":")
                        && initial.dropFirst(kind.count + 1).wholeMatch(of: /\[[1-9][0-9]*\]/)
                            != nil
                        && owner["suite"][kind].text != initial
                        && FileManager.default.destinationOfSymbolicLink(atPath: current)
                            == owner["suite"][kind].text
                        && MediaEpisodeFixture.sameFile(current, "/proc/\(agent)/ns/" + kind),
                    "Foreign camera \(kind) namespace"
                )
            }
        }

        static func owned(_ path: String, mode: mode_t) throws {
            let st = try MediaEpisodeFixture.status(path, follow: false)
            try mediaRequire(
                st.st_uid == 0 && st.st_mode == mode
                    && URL(fileURLWithPath: path).resolvingSymlinksInPath().path == path,
                "Unexpected camera fixture ownership or file type"
            )
        }

        private func credentials() throws -> [String: MediaJSON] {
            let file = URL(fileURLWithPath: "/var/lib/wendy/camera-credentials.json")
            guard FileManager.default.fileExists(atPath: file.path) else { return [:] }
            return try JSONDecoder().decode([String: MediaJSON].self, from: Data(contentsOf: file))
        }

        private func network(_ args: [String]) async throws -> [MediaJSON] {
            let row = try await cli.run(
                executable: "/usr/bin/env",
                arguments: ["ip", "-j"] + args,
                timeoutSeconds: 4
            )
            try row.requireSuccess()
            return try JSONDecoder().decode([MediaJSON].self, from: Data(row.stdout.utf8))
        }

        func prepare() async throws {
            try mediaRequire(
                (try? MediaEpisodeFixture.status(intent.path, follow: false)) == nil
                    && credentials().isEmpty,
                "Camera login already present"
            )
            try mediaRequire(
                Int64(MediaEpisodeFixture.status("/run/netns/campeer").st_ino)
                    == owner["peerNamespace"].int,
                "Camera peer namespace changed"
            )
            let links = try await network(["-d", "link", "show"])
            try mediaRequire(
                try links.map { try $0["ifname"].text }.sorted() == ["camera0", "lo"],
                "Unexpected camera network"
            )
            let link = try #require(try links.first { try $0["ifname"].text == "camera0" })
            let peer = owner["link"]["source0"]
            try mediaRequire(
                link["linkinfo"]["info_kind"].text == "veth"
                    && link["address"].text == "02:70:40:00:00:01"
                    && link["flags"].rows.contains(.string("LOWER_UP"))
                    && peer["mac"].text == Self.mac
                    && peer["ipv4"].text == Self.address && link["ifindex"] == peer["peer"]
                    && link["link_index"] == peer["index"],
                "Unexpected camera veth"
            )
            let interfaces = try await network(["-4", "addr", "show", "dev", "camera0"])
            let addresses = try #require(interfaces.only)["addr_info"].rows
            try mediaRequire(
                addresses.only?["local"] == .string("192.0.2.1")
                    && addresses.only?["prefixlen"] == .integer(30),
                "Unexpected camera subnet"
            )
            let probe = try await cli.run(
                executable: "/tmp/bin/ffmpeg",
                arguments: [
                    "-nostdin", "-v", "error", "-rtsp_transport", "tcp", "-i",
                    "rtsp://192.0.2.2/camera/overview",
                    "-t", "0.1", "-f", "null", "-",
                ],
                timeoutSeconds: 8
            )
            try mediaRequire(
                !probe.timedOut && (probe.status.exitCode ?? 0) > 0
                    && probe.stderr.contains("401 Unauthorized"),
                "Missing anonymous RTSP challenge"
            )
            let neighbors = try await network([
                "neigh", "show", "to", Self.address, "dev", "camera0",
            ])
            try mediaRequire(
                neighbors.only?["dst"] == .string(Self.address)
                    && neighbors.only?["lladdr"] == .string(Self.mac),
                "Unexpected camera neighbor"
            )
        }

        func record(_ id: Int) throws -> MediaJSON {
            let file = URL(fileURLWithPath: "/var/lib/wendy/cameras.json")
            let rows = try JSONDecoder().decode([MediaJSON].self, from: Data(contentsOf: file))
            let row = try #require(rows.filter { $0["id"] == .integer(Int64(id)) }.only)
            try mediaRequire(
                (200...255).contains(id) && row["mac"] == .string(Self.mac)
                    && row["address"] == .string(Self.address),
                "Unexpected camera identity"
            )
            return row
        }

        func login(_ id: Int) async throws {
            _ = try record(id)
            try Data(String(id).utf8).write(to: intent, options: .withoutOverwriting)
            let file = Self.root + "/password"
            try Self.owned(file, mode: S_IFREG | 0o600)
            let password = try String(contentsOfFile: file, encoding: .utf8)
            try mediaRequire(
                !password.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty,
                "Empty fixture login"
            )
            let login = try await cli.run(
                executable: "/bin/sh",
                arguments: [
                    "-c",
                    #"WENDY_CAMERA_PASSWORD=$(cat "$1") || exit; export WENDY_CAMERA_PASSWORD; shift; exec "$@""#,
                    "camera-login", file, binary, "--device", target, "device", "camera", "login",
                    String(id), "--user", "qualification",
                ],
                timeoutSeconds: 12
            )
            try mediaRequire(login.status.isSuccess, "Camera login failed")
        }

        static func cleanup(_ cli: WendyE2ESession) async throws {
            let intent = try loginIntent(cli)
            guard FileManager.default.fileExists(atPath: intent.path) else { return }
            let camera = try Self(cli)
            let id = try #require(Int(try MediaEpisodeFixture.text(intent.path)))
            _ = try camera.record(id)
            let forget = try await cli.run(
                executable: camera.binary,
                arguments: ["--device", camera.target, "device", "camera", "forget", String(id)],
                timeoutSeconds: 12
            )
            try forget.requireSuccess()
            try mediaRequire(camera.credentials()[Self.mac] == nil, "Camera credential retained")
            try FileManager.default.removeItem(at: intent)
        }
    }

    extension Array {
        fileprivate var only: Element? { count == 1 ? first : nil }
    }
#endif
