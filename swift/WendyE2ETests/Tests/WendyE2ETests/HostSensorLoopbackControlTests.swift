import Foundation
import Testing
import WendyE2ETesting

#if os(macOS) || os(Linux)
    @Suite(.serialized)
    struct HostSensorLoopbackControlTests {
        private let release = "7.2.0-ci"

        @Test
        func `complete host support passes and loads both modules`() async throws {
            let fixture = try Fixture(release: release)
            let result = try await fixture.run()

            #expect(result.status.isSuccess, "\(result.stdout)\n\(result.stderr)")
            #expect(result.stdout.contains("PASS: host sensor loopback support (video-audio)"))
            #expect(
                try fixture.modprobeCalls() == [
                    "v4l2loopback devices=0 exclusive_caps=1", "snd-aloop",
                ]
            )
        }

        @Test
        func `video scope does not require the audio module`() async throws {
            let fixture = try Fixture(release: release)
            let result = try await fixture.run(
                scope: "video",
                environment: [
                    "MISSING_MODULE": "snd-aloop"
                ]
            )

            #expect(result.status.isSuccess, "\(result.stdout)\n\(result.stderr)")
            #expect(try fixture.modprobeCalls() == ["v4l2loopback devices=0 exclusive_caps=1"])
        }

        @Test
        func `each missing module fails`() async throws {
            for module in ["v4l2loopback", "snd-aloop"] {
                let fixture = try Fixture(release: release)
                let result = try await fixture.run(environment: ["MISSING_MODULE": module])
                fixture.expectFailure(result, containing: "\(module) is missing")
            }
        }

        @Test
        func `module file must belong to the running kernel`() async throws {
            let fixture = try Fixture(release: release)
            fixture.expectFailure(
                try await fixture.run(environment: ["WRONG_KERNEL": "1"]),
                containing: "outside the running kernel"
            )
        }

        @Test
        func `module must support the current control ABI`() async throws {
            let fixture = try Fixture(release: release)
            fixture.expectFailure(
                try await fixture.run(environment: ["MODULE_VERSION": "0.14.0"]),
                containing: "0.15.x control ABI"
            )
        }

        @Test
        func `installed vermagic must match the running kernel`() async throws {
            let fixture = try Fixture(release: release)
            fixture.expectFailure(
                try await fixture.run(environment: ["MODULE_VERMAGIC": "6.8.0 SMP"]),
                containing: "vermagic '6.8.0 SMP'"
            )
        }

        @Test
        func `stale loaded module fails`() async throws {
            let fixture = try Fixture(release: release)
            try "0.14.0\n".write(
                to: fixture.root.appendingPathComponent("sys/module/v4l2loopback/version"),
                atomically: true,
                encoding: .utf8
            )
            fixture.expectFailure(
                try await fixture.run(),
                containing: "differs from installed"
            )
        }

        @Test
        func `each required device endpoint must be a character device`() async throws {
            for path in ["dev/v4l2loopback", "dev/snd/pcmC2D0p", "dev/snd/pcmC2D1c"] {
                let fixture = try Fixture(release: release)
                let endpoint = fixture.root.appendingPathComponent(path)
                try FileManager.default.removeItem(at: endpoint)
                fixture.expectFailure(
                    try await fixture.run(),
                    containing: "missing host character device \(endpoint.path)"
                )
            }
        }

        @Test
        func `regular file is not a device endpoint`() async throws {
            let fixture = try Fixture(release: release)
            let endpoint = fixture.root.appendingPathComponent("dev/v4l2loopback")
            try FileManager.default.removeItem(at: endpoint)
            try Data("not a device".utf8).write(to: endpoint)
            fixture.expectFailure(
                try await fixture.run(),
                containing: "missing host character device"
            )
        }

        @Test
        func `loaded audio module must expose an ALSA loopback card`() async throws {
            let fixture = try Fixture(release: release)
            try "PhysicalCard\n".write(
                to: fixture.root.appendingPathComponent("sys/class/sound/card2/id"),
                atomically: true,
                encoding: .utf8
            )
            fixture.expectFailure(try await fixture.run(), containing: "no ALSA Loopback card")
        }

        @Test
        func `successful audio module load must leave the module present`() async throws {
            let fixture = try Fixture(release: release)
            try FileManager.default.removeItem(
                at: fixture.root.appendingPathComponent("sys/module/snd_aloop")
            )
            fixture.expectFailure(
                try await fixture.run(),
                containing: "snd-aloop is not loaded"
            )
        }

        @Test
        func `each module load failure is reported`() async throws {
            for module in ["v4l2loopback", "snd-aloop"] {
                let fixture = try Fixture(release: release)
                fixture.expectFailure(
                    try await fixture.run(environment: ["UNLOADABLE_MODULE": module]),
                    containing: "\(module) cannot load"
                )
            }
        }
    }

    private final class Fixture: Sendable {
        let root: URL
        let bin: URL
        let release: String
        let check: URL

        init(release: String) throws {
            self.release = release
            let sourceRoot = URL(fileURLWithPath: #filePath)
                .deletingLastPathComponent()  // Tests/WendyE2ETests
                .deletingLastPathComponent()  // Tests
                .deletingLastPathComponent()  // WendyE2ETests
                .deletingLastPathComponent()  // swift
                .deletingLastPathComponent()  // repo root
            check = sourceRoot.appendingPathComponent(
                ".github/ci-tests/host-sensor-loopback/check.sh"
            )
            root = FileManager.default.temporaryDirectory
                .appendingPathComponent("host-loopback-\(UUID().uuidString)")
            bin = root.appendingPathComponent("bin")
            try FileManager.default.createDirectory(at: bin, withIntermediateDirectories: true)
            let modules = root.appendingPathComponent("lib/modules/\(release)")
            try FileManager.default.createDirectory(at: modules, withIntermediateDirectories: true)
            for module in ["v4l2loopback", "snd-aloop"] {
                try Data("fixture module".utf8).write(
                    to: modules.appendingPathComponent(module + ".ko")
                )
            }
            try write("0.15.4\n", to: "sys/module/v4l2loopback/version")
            try write("Loopback\n", to: "sys/class/sound/card2/id")
            try FileManager.default.createDirectory(
                at: root.appendingPathComponent("sys/module/snd_aloop"),
                withIntermediateDirectories: true
            )
            for path in ["dev/v4l2loopback", "dev/snd/pcmC2D0p", "dev/snd/pcmC2D1c"] {
                let endpoint = root.appendingPathComponent(path)
                try FileManager.default.createDirectory(
                    at: endpoint.deletingLastPathComponent(),
                    withIntermediateDirectories: true
                )
                try FileManager.default.createSymbolicLink(
                    atPath: endpoint.path,
                    withDestinationPath: "/dev/null"
                )
            }
            try Self.writeTool(at: bin.appendingPathComponent("fake-tool"))
            for name in ["uname", "id", "sleep", "timeout", "modinfo", "modprobe"] {
                try FileManager.default.createSymbolicLink(
                    atPath: bin.appendingPathComponent(name).path,
                    withDestinationPath: "fake-tool"
                )
            }
        }

        func run(
            scope: String = "video-audio",
            environment overrides: [String: String] = [:]
        ) async throws -> WendyE2EShellResult {
            let environment = [
                "FIXTURE_ROOT": root.path,
                "FIXTURE_RELEASE": release,
                "HOME": root.path,
                "PATH": "\(bin.path):/usr/bin:/bin",
                "TMPDIR": root.path,
            ].merging(overrides) { _, override in override }
            return try await WendyE2ESession.with(.current) { session in
                try await session.run(
                    executable: "/bin/sh",
                    arguments: [check.path, scope, root.path],
                    environment: environment,
                    timeoutSeconds: 15,
                    recording: .privateCommand
                )
            }
        }

        func expectFailure(_ result: WendyE2EShellResult, containing expected: String) {
            #expect(!result.status.isSuccess, "\(result.stdout)\n\(result.stderr)")
            #expect((result.stdout + result.stderr).contains(expected))
            #expect(!result.stdout.contains("PASS:"))
        }

        func modprobeCalls() throws -> [String] {
            let path = root.appendingPathComponent("modprobe.log")
            guard FileManager.default.fileExists(atPath: path.path) else { return [] }
            return try String(contentsOf: path, encoding: .utf8).split(separator: "\n").map(
                String.init
            )
        }

        private func write(_ value: String, to path: String) throws {
            let file = root.appendingPathComponent(path)
            try FileManager.default.createDirectory(
                at: file.deletingLastPathComponent(),
                withIntermediateDirectories: true
            )
            try value.write(to: file, atomically: true, encoding: .utf8)
        }

        private static func writeTool(at path: URL) throws {
            let body = #"""
                #!/bin/sh
                name=${0##*/}
                root=$FIXTURE_ROOT
                release=$FIXTURE_RELEASE
                case "$name" in
                  uname) [ "$1" = "-s" ] && echo Linux || echo "$release" ;;
                  id) echo 0 ;;
                  sleep) exit 0 ;;
                  timeout) shift; exec "$@" ;;
                  modinfo)
                    module=
                    previous=
                    field=
                    for argument do
                      module=$argument
                      if [ "$previous" = "-F" ]; then field=$argument; fi
                      previous=$argument
                    done
                    if [ "$module" = "${MISSING_MODULE:-}" ]; then
                      echo "modinfo: module not found" >&2
                      exit 1
                    fi
                    case "$field" in
                      version) echo "${MODULE_VERSION:-0.15.4}" ;;
                      vermagic) echo "${MODULE_VERMAGIC:-$release SMP preempt mod_unload aarch64}" ;;
                      *)
                        if [ -n "${WRONG_KERNEL:-}" ]; then release=wrong-kernel; fi
                        echo "$root/lib/modules/$release/$module.ko" ;;
                    esac ;;
                  modprobe)
                    printf '%s\n' "$*" >> "$root/modprobe.log"
                    if [ "$1" = "${UNLOADABLE_MODULE:-}" ]; then
                      echo "modprobe: invalid module format" >&2
                      exit 1
                    fi ;;
                  *) echo "unexpected fake tool $name" >&2; exit 99 ;;
                esac
                """#
            try body.write(to: path, atomically: true, encoding: .utf8)
            try FileManager.default.setAttributes(
                [.posixPermissions: 0o700],
                ofItemAtPath: path.path
            )
        }

        deinit {
            try? FileManager.default.removeItem(at: root)
        }
    }
#endif
