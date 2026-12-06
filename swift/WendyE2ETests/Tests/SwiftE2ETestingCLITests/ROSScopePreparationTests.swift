#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting

    #if os(macOS)
        import Darwin
    #else
        import Glibc
    #endif

    @testable import SwiftE2ETestingCLI

    @Suite
    struct ROSScopePreparationTests {
        private let repository = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .deletingLastPathComponent().deletingLastPathComponent()

        /// Prepares the pinned ROS scope image and Go runtime controls without using
        /// a host Docker engine. Commands are intercepted by owned inert executables;
        /// the manifest, staged bytes, compile overlays, command order, and cleanup
        /// ownership remain observable.
        @Test
        func `prepares only the owned ROS image and records source identities`() async throws {
            let root = try CoverageIO.temporaryDirectory()
            defer { try? FileManager.default.removeItem(at: root) }
            let output = root.appendingPathComponent("prepared", isDirectory: true)
            let state = root.appendingPathComponent("state", isDirectory: true)
            let bin = root.appendingPathComponent("bin", isDirectory: true)
            try FileManager.default.createDirectory(at: state, withIntermediateDirectories: false)
            try FileManager.default.createDirectory(at: bin, withIntermediateDirectories: false)
            let dockerLog = root.appendingPathComponent("docker.log")
            let goLog = root.appendingPathComponent("go.log")
            try Self.writeExecutable(Self.dockerStub, to: bin.appendingPathComponent("docker"))
            try Self.writeExecutable(Self.goStub, to: bin.appendingPathComponent("go"))
            let environment = [
                "PATH": bin.path + ":/usr/bin:/bin",
                "HOME": root.path,
                "TMPDIR": root.path,
                "FAKE_DOCKER_STATE": state.path,
                "FAKE_DOCKER_LOG": dockerLog.path,
                "FAKE_GO_LOG": goLog.path,
            ]

            let preparation = try await ROSScopeRuntimePreparation(
                repository: repository,
                output: output,
                environment: environment
            )
            try await preparation.run()

            #expect(
                FileManager.default.fileExists(
                    atPath: output.appendingPathComponent("manifest.json").path
                )
            )
            let manifest = try CoverageIO.read(output.appendingPathComponent("manifest.json"))
            #expect(manifest["status"] as? String == "prepared")
            #expect(manifest["architecture"] as? String == "arm64")
            #expect(
                (manifest["image"] as? String)?.hasPrefix("docker.io/library/wendy-ros-scope:")
                    == true
            )
            #expect((manifest["cleanup_errors"] as? [String])?.isEmpty == true)
            #expect((manifest["archive_sha256"] as? String)?.count == 64)

            let context = output.appendingPathComponent("context", isDirectory: true)
            let staged = try #require(manifest["staged_sha256"] as? [String: String])
            #expect(staged.count == ROSScopeRuntimePreparation.stagedSources.count)
            for name in ROSScopeRuntimePreparation.stagedSources.keys {
                let source = repository.appendingPathComponent(
                    ROSScopeRuntimePreparation.stagedSources[name]!
                )
                let target = context.appendingPathComponent(name)
                #expect(try Data(contentsOf: source) == Data(contentsOf: target))
                #expect(staged[name]?.count == 64)
            }
            #expect(
                FileManager.default.fileExists(
                    atPath: output.appendingPathComponent("old-loopback.test").path
                )
            )
            #expect(
                FileManager.default.fileExists(
                    atPath: output.appendingPathComponent("fail-open-routes.test").path
                )
            )
            #expect(
                !FileManager.default.fileExists(
                    atPath: state.appendingPathComponent("container-label").path
                )
            )
            #expect(
                !FileManager.default.fileExists(
                    atPath: state.appendingPathComponent("image-label").path
                )
            )

            let dockerCalls = try String(contentsOf: dockerLog, encoding: .utf8)
            #expect(dockerCalls.contains("context show"))
            #expect(dockerCalls.contains("buildx inspect default"))
            #expect(dockerCalls.contains("buildx build"))
            #expect(dockerCalls.contains("run --name"))
            #expect(dockerCalls.contains("image save"))
            #expect(dockerCalls.contains("container inspect"))
            #expect(dockerCalls.contains("container rm --force"))
            #expect(dockerCalls.contains("image inspect"))
            #expect(dockerCalls.contains("image rm"))
            let goCalls = try String(contentsOf: goLog, encoding: .utf8)
            #expect(goCalls.components(separatedBy: "go test ").count == 3)
        }

        /// A failed image build still runs ownership-checked cleanup and writes a
        /// failed manifest. The image tag is removed only when its label matches
        /// this preparation's random owner value.
        @Test
        func `cleans its failed build and records a failed manifest`() async throws {
            let root = try CoverageIO.temporaryDirectory()
            defer { try? FileManager.default.removeItem(at: root) }
            let output = root.appendingPathComponent("prepared", isDirectory: true)
            let state = root.appendingPathComponent("state", isDirectory: true)
            let bin = root.appendingPathComponent("bin", isDirectory: true)
            try FileManager.default.createDirectory(at: state, withIntermediateDirectories: false)
            try FileManager.default.createDirectory(at: bin, withIntermediateDirectories: false)
            let environment = [
                "PATH": bin.path + ":/usr/bin:/bin",
                "HOME": root.path,
                "TMPDIR": root.path,
                "FAKE_DOCKER_STATE": state.path,
                "FAKE_DOCKER_LOG": root.appendingPathComponent("docker.log").path,
                "FAKE_GO_LOG": root.appendingPathComponent("go.log").path,
                "FAKE_FAIL_BUILD": "1",
            ]
            try Self.writeExecutable(Self.dockerStub, to: bin.appendingPathComponent("docker"))
            try Self.writeExecutable(Self.goStub, to: bin.appendingPathComponent("go"))

            let preparation = try await ROSScopeRuntimePreparation(
                repository: repository,
                output: output,
                environment: environment
            )
            await #expect(throws: (any Error).self) { try await preparation.run() }

            let manifest = try CoverageIO.read(output.appendingPathComponent("manifest.json"))
            #expect(manifest["status"] as? String == "failed")
            #expect((manifest["archive_sha256"] as? String) == nil)
            #expect(
                !FileManager.default.fileExists(
                    atPath: state.appendingPathComponent("image-label").path
                )
            )
        }

        @Test
        func `refuses to remove an image after its ownership label changes`() async throws {
            let root = try CoverageIO.temporaryDirectory()
            defer { try? FileManager.default.removeItem(at: root) }
            let output = root.appendingPathComponent("prepared", isDirectory: true)
            let state = root.appendingPathComponent("state", isDirectory: true)
            let bin = root.appendingPathComponent("bin", isDirectory: true)
            try FileManager.default.createDirectory(at: state, withIntermediateDirectories: false)
            try FileManager.default.createDirectory(at: bin, withIntermediateDirectories: false)
            let dockerLog = root.appendingPathComponent("docker.log")
            let environment = [
                "PATH": bin.path + ":/usr/bin:/bin",
                "HOME": root.path,
                "TMPDIR": root.path,
                "FAKE_DOCKER_STATE": state.path,
                "FAKE_DOCKER_LOG": dockerLog.path,
                "FAKE_GO_LOG": root.appendingPathComponent("go.log").path,
                "FAKE_FOREIGN_IMAGE": "1",
            ]
            try Self.writeExecutable(Self.dockerStub, to: bin.appendingPathComponent("docker"))
            try Self.writeExecutable(Self.goStub, to: bin.appendingPathComponent("go"))

            let preparation = try await ROSScopeRuntimePreparation(
                repository: repository,
                output: output,
                environment: environment
            )
            await #expect(throws: (any Error).self) { try await preparation.run() }

            let manifest = try CoverageIO.read(output.appendingPathComponent("manifest.json"))
            #expect(manifest["status"] as? String == "failed")
            #expect((manifest["cleanup_errors"] as? [String])?.count == 1)
            #expect(
                FileManager.default.fileExists(
                    atPath: state.appendingPathComponent("image-label").path
                )
            )
            let dockerCalls = try String(contentsOf: dockerLog, encoding: .utf8)
            #expect(dockerCalls.contains("container rm --force"))
            #expect(dockerCalls.contains("image inspect"))
            #expect(!dockerCalls.contains("image rm"))
        }

        /// SIGTERM during a build still removes only the owned image and writes
        /// a failed manifest before the command returns.
        @Test
        func `cleans its owned image when preparation receives SIGTERM`() async throws {
            let root = try CoverageIO.temporaryDirectory()
            defer { try? FileManager.default.removeItem(at: root) }
            let output = root.appendingPathComponent("prepared", isDirectory: true)
            let state = root.appendingPathComponent("state", isDirectory: true)
            let bin = root.appendingPathComponent("bin", isDirectory: true)
            try FileManager.default.createDirectory(at: state, withIntermediateDirectories: false)
            try FileManager.default.createDirectory(at: bin, withIntermediateDirectories: false)
            let started = root.appendingPathComponent("build-started")
            let environment = [
                "PATH": bin.path + ":/usr/bin:/bin",
                "HOME": root.path,
                "TMPDIR": root.path,
                "FAKE_DOCKER_STATE": state.path,
                "FAKE_DOCKER_LOG": root.appendingPathComponent("docker.log").path,
                "FAKE_GO_LOG": root.appendingPathComponent("go.log").path,
                "FAKE_BUILD_STARTED": started.path,
                "FAKE_BLOCK_BUILD": "1",
            ]
            try Self.writeExecutable(Self.dockerStub, to: bin.appendingPathComponent("docker"))
            try Self.writeExecutable(Self.goStub, to: bin.appendingPathComponent("go"))
            let session = try await WendyE2ESession.begin(
                for: .current,
                workingDirectory: repository.path
            )
            let cli = try Self.cliExecutable()
            let exit = try await session.withProcess(
                executable: cli.path,
                arguments: [
                    "ros-scope", "prepare", "--repository", repository.path,
                    "--output", output.path,
                ],
                environment: environment,
                timeoutSeconds: 10
            ) { process in
                try await Self.waitForFile(started)
                try await process.signal(SIGTERM, deadline: .now + .seconds(2))
                return try await process.wait(deadline: .now + .seconds(8))
            }
            #expect(!exit.isSuccess)

            let manifest = try CoverageIO.read(output.appendingPathComponent("manifest.json"))
            #expect(manifest["status"] as? String == "failed")
            #expect(
                !FileManager.default.fileExists(
                    atPath: state.appendingPathComponent("image-label").path
                )
            )
            let dockerCalls = try String(
                contentsOf: root.appendingPathComponent("docker.log"),
                encoding: .utf8
            )
            #expect(dockerCalls.contains("image inspect"))
            #expect(dockerCalls.contains("image rm"))
        }

        private static func writeExecutable(_ contents: String, to url: URL) throws {
            try Data(contents.utf8).write(to: url, options: .atomic)
            try FileManager.default.setAttributes(
                [.posixPermissions: 0o755],
                ofItemAtPath: url.path
            )
        }

        private static func waitForFile(_ url: URL) async throws {
            let deadline = ContinuousClock.now + .seconds(5)
            while ContinuousClock.now < deadline {
                if FileManager.default.fileExists(atPath: url.path) { return }
                try await Task.sleep(for: .milliseconds(10))
            }
            throw NSError(
                domain: "ROSScopePreparationTests",
                code: 1,
                userInfo: [NSLocalizedDescriptionKey: "Timed out waiting for fixture marker"]
            )
        }

        private static func cliExecutable() throws -> URL {
            let repositoryRoot = URL(fileURLWithPath: #filePath)
                .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
                .deletingLastPathComponent().deletingLastPathComponent()
            let packageRoot = URL(
                fileURLWithPath: repositoryRoot.appendingPathComponent("swift/WendyE2ETests").path,
                isDirectory: true
            )
            let candidates = [
                packageRoot.appendingPathComponent(".build/out/Products/Debug/swift-e2e-testing"),
                packageRoot.appendingPathComponent(".build/debug/swift-e2e-testing"),
            ]
            if let candidate = candidates.first(where: {
                FileManager.default.isExecutableFile(atPath: $0.path)
            }) {
                return candidate
            }

            var directory = URL(fileURLWithPath: CommandLine.arguments[0])
                .deletingLastPathComponent()
            for _ in 0..<8 {
                let candidate = directory.appendingPathComponent("swift-e2e-testing")
                if FileManager.default.isExecutableFile(atPath: candidate.path) { return candidate }
                directory = directory.deletingLastPathComponent()
            }
            throw NSError(
                domain: "ROSScopePreparationTests",
                code: 2,
                userInfo: [NSLocalizedDescriptionKey: "Could not locate the built Swift E2E CLI"]
            )
        }

        private static let goStub = """
            #!/bin/sh
            printf 'go %s\\n' "$*" >> "$FAKE_GO_LOG"
            if [ "$1" = test ]; then
              while [ "$#" -gt 0 ]; do
                if [ "$1" = -o ]; then
                  printf 'fixture-test-binary\\n' > "$2"
                  break
                fi
                shift
              done
            fi
            exit 0
            """

        private static let dockerStub = """
            #!/bin/sh
            set -eu
            printf '%s\\n' "$*" >> "$FAKE_DOCKER_LOG"
            state="$FAKE_DOCKER_STATE"
            case "$1:$2" in
              context:show)
                printf 'default\\n'
                ;;
              buildx:inspect)
                printf 'Name: default\\nDriver: docker\\n'
                ;;
              info:--format)
                printf 'aarch64\\n'
                ;;
              buildx:build)
                shift 2
                while [ "$#" -gt 0 ]; do
                  case "$1" in
                    --label) printf '%s' "$2" > "$state/image-label"; shift 2 ;;
                    --tag) printf '%s' "$2" > "$state/image-name"; shift 2 ;;
                    *) shift ;;
                  esac
                done
              if [ "${FAKE_BLOCK_BUILD:-}" = 1 ]; then
                : > "$FAKE_BUILD_STARTED"
                while :; do sleep 1; done
              fi
                if [ "${FAKE_FAIL_BUILD:-}" = 1 ]; then
                  echo build-failed >&2
                  exit 23
                fi
                ;;
              run:--name)
                shift
                while [ "$#" -gt 0 ]; do
                  case "$1" in
                    --name) printf '%s' "$2" > "$state/container-name"; shift 2 ;;
                    --label) printf '%s' "$2" > "$state/container-label"; shift 2 ;;
                    *) shift ;;
                  esac
                done
                ;;
              image:save)
                shift 2
                [ "$1" = --output ]
                printf 'inert-archive\\n' > "$2"
                ;;
              container:inspect)
                [ -f "$state/container-label" ] || { echo 'No such container' >&2; exit 1; }
                label=$(cat "$state/container-label")
                printf '[{"Config":{"Labels":{"dev.wendy.regression.ros-scope":"%s"}}}]\\n' "${label#*=}"
                ;;
              image:inspect)
                [ -f "$state/image-label" ] || { echo 'No such image' >&2; exit 1; }
                label=$(cat "$state/image-label")
                if [ "${FAKE_FOREIGN_IMAGE:-}" = 1 ]; then label='dev.wendy.regression.ros-scope=foreign'; fi
                printf '[{"Config":{"Labels":{"dev.wendy.regression.ros-scope":"%s"}}}]\\n' "${label#*=}"
                ;;
              container:rm)
                rm -f "$state/container-label" "$state/container-name"
                ;;
              image:rm)
                rm -f "$state/image-label" "$state/image-name"
                ;;
              *) echo "unexpected docker call: $*" >&2; exit 97 ;;
            esac
            """
    }
#endif
