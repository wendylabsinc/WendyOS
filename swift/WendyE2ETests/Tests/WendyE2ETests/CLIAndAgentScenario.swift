import Foundation
import Testing
import WendyE2ETesting

final class CLIAndAgentScenario: WendyE2EScenario, Sendable {
    // MARK: - Internal

    typealias Hook =
        @Sendable (_ cli: WendyE2ESession, _ agent: WendyE2ESession) async throws -> Void

    init(
        before: Hook? = nil,
        after: Hook? = nil
    ) {
        self.before = before
        self.after = after
    }

    func run<Result>(
        authenticated: Bool = true,
        useDeviceCache: Bool = false,
        ownsAgentLifecycle: Bool = false,
        mesh: (any MeshAgentCoverageAdapter)? = nil,
        isolation: WendyE2EIsolation = WendyE2EEnvironment.isolation,
        filePath: String = #filePath,
        function: String = #function,
        line: Int = #line,
        _ body: @Sendable (_ cli: WendyE2ESession, _ agent: WendyE2ESession) async throws -> Result
    ) async throws -> Result {
        let recorder = try WendyE2ERecorder(filePath: filePath, function: function, line: line)
        let capture = try WendyE2ECoverage.begin(
            recorder: recorder,
            ownsAgentLifecycle: ownsAgentLifecycle,
            mesh: mesh
        )
        var result: Result?
        var primaryError: (any Error)?

        do {
            let (cli, agent) = try await self.setUp(
                authenticated: authenticated,
                useDeviceCache: useDeviceCache,
                isolation: isolation,
                recorder: recorder
            )
            do {
                if let before { try await before(cli, agent) }
                result = try await body(cli, agent)
            } catch { primaryError = error }

            do {
                if let after { try await after(cli, agent) }
            } catch { primaryError = primaryError ?? error }

            do { try await Self.tearDown(cli: cli, agent: agent) } catch {
                primaryError = primaryError ?? error
            }
        } catch {
            // setUp already tears down any partially created sessions.
            primaryError = primaryError ?? error
        }
        do { try capture?.finish(succeeded: primaryError == nil) } catch {
            FileHandle.standardError.write(Data("ERROR: E2E coverage: \(error)\n".utf8))
            primaryError = primaryError ?? error
        }

        if let primaryError {
            throw primaryError
        }

        return result!
    }

    func runWithCloudObserver(
        filePath: String = #filePath,
        function: String = #function,
        line: Int = #line,
        _ body: @Sendable (_ cli: WendyE2ESession, _ observer: WendyE2ESession) async throws -> Void
    ) async throws {
        try #require(WendyE2EEnvironment.isolation == .perTest && CloudReferenceFixture.enabled)
        try await run(filePath: filePath, function: function, line: line) { cli, _ in
            let home = try #require(cli.env["HOME"])
            let testDirectory = Self.parentPath(Self.parentPath(home))
            let sandbox = Self.roleSandbox(
                role: "cloudObserver",
                runDirectory: nil,
                fallbackTestDirectory: testDirectory,
                testName: "",
                isolation: .perTest
            )
            // Keep the managed binary and per-test counters from the primary CLI.
            let environment = cli.env.merging(
                Self.roleEnvironment(sandbox: sandbox, binDirectory: nil, machineOS: cli.machine.os)
            ) { _, observerValue in observerValue }
            let observer = try await WendyE2ESession.begin(
                for: cli.machine,
                workingDirectory: sandbox.workingDirectory,
                env: environment,
                recorder: cli.recorder
            )
            var primaryError: (any Error)?
            do {
                try await Self.installCLIAuthFixture(into: observer)
                try await body(cli, observer)
            } catch { primaryError = error }
            do { try await CloudReferenceFixture.cleanUp(observer) } catch {
                Issue.record("Cloud observer cleanup failed: \(error)")
                primaryError = primaryError ?? error
            }
            do { try await observer.end() } catch { primaryError = primaryError ?? error }
            if let primaryError { throw primaryError }
        }
    }

    private static var requiresLimitedAuth: Bool {
        CloudReferenceFixture.enabled || CloudReferenceFixture.lanEnabled || httpAppTestsEnabled
            || DevCloudEnrollmentFixture.enabled
    }

    // MARK: - Private

    private let before: Hook?
    private let after: Hook?

    private func setUp(
        authenticated: Bool,
        useDeviceCache: Bool,
        isolation: WendyE2EIsolation,
        recorder: WendyE2ERecorder
    ) async throws -> (cli: WendyE2ESession, agent: WendyE2ESession) {
        if authenticated && Self.requiresLimitedAuth {
            guard isolation == .perTest, WendyE2EEnvironment.cliAuthConfigPath != nil else {
                throw NSError(
                    domain: "CLIAndAgentScenario",
                    code: 1,
                    userInfo: [
                        NSLocalizedDescriptionKey:
                            "Hardware specs require per-test isolation and an explicit limited CLI auth fixture."
                    ]
                )
            }
        }
        let cacheSource = useDeviceCache ? WendyE2EEnvironment.cliDeviceCachePath : nil
        if cacheSource != nil && !(authenticated && isolation == .perTest) {
            throw NSError(
                domain: "CLIAndAgentScenario",
                code: 1,
                userInfo: [
                    NSLocalizedDescriptionKey:
                        "Device cache fixtures require authenticated per-test isolation."
                ]
            )
        }
        var cliSession: WendyE2ESession?
        var agentSession: WendyE2ESession?
        var stagedAuth: String?

        do {
            let repositoryRootDirectoryURL = Self.repositoryRootDirectoryURL()
            let testDirectoryURL = URL(
                fileURLWithPath: recorder.testDirectoryPath,
                isDirectory: true
            )
            let testName = testDirectoryURL.lastPathComponent
            let testDirectoryName = Self.path(
                testDirectoryURL.deletingLastPathComponent().lastPathComponent,
                testName
            )
            let fallbackTestDirectory = testDirectoryURL.path
            let resetDirectoriesOnFirstCommand =
                isolation == .perRun
                && !WendyE2EEnvironment.parallel
            let cliMachine = WendyE2EMachine.cli
            let agentMachine = WendyE2EMachine.agent
            let cliOS = cliMachine.os
            let agentOS = agentMachine.os
            let cliSandbox = Self.roleSandbox(
                role: "cli",
                runDirectory: WendyE2EEnvironment.cliRunDirectory,
                fallbackTestDirectory: fallbackTestDirectory,
                testName: testDirectoryName,
                isolation: isolation
            )
            let cliBinDirectory = Self.roleBinDirectory(
                explicitDirectory: WendyE2EEnvironment.cliBinDirectory,
                runDirectory: WendyE2EEnvironment.cliRunDirectory,
                fallbackDirectory: repositoryRootDirectoryURL.appendingPathComponent("go/bin").path
            )
            var cliEnvironment = Self.roleEnvironment(
                sandbox: cliSandbox,
                binDirectory: cliBinDirectory,
                machineOS: cliOS
            )
            if let directory = recorder.goCoverageDirectoryPath {
                cliEnvironment["GOCOVERDIR"] = directory
            }
            let agentSandbox = Self.roleSandbox(
                role: "agent",
                runDirectory: WendyE2EEnvironment.agentRunDirectory,
                fallbackTestDirectory: fallbackTestDirectory,
                testName: testDirectoryName,
                isolation: isolation
            )
            let agentBinDirectory = Self.roleBinDirectory(
                explicitDirectory: WendyE2EEnvironment.agentBinDirectory,
                runDirectory: WendyE2EEnvironment.agentRunDirectory,
                fallbackDirectory: nil
            )
            let agentEnv = Self.roleEnvironment(
                sandbox: agentSandbox,
                binDirectory: agentBinDirectory,
                machineOS: agentOS
            )
            let cli = try await WendyE2ESession.begin(
                for: cliMachine,
                workingDirectory: cliSandbox.workingDirectory,
                env: cliEnvironment,
                resetDirectoriesOnFirstCommand: resetDirectoriesOnFirstCommand,
                recorder: recorder
            )
            cliSession = cli
            var needsAuthCopy = authenticated
            if authenticated, isolation == .none, cliOS == .windows {
                let source = WendyE2EEnvironment.cliAuthConfigPath ?? ""
                needsAuthCopy = try await cli.sh(
                    """
                    $source = \(Self.powerShellQuote(source))
                    $target = [IO.Path]::GetFullPath((Join-Path (Join-Path $env:HOME '.wendy') 'config.json'))
                    $sameConfig = $false
                    if ($source -and (Test-Path -LiteralPath $source -PathType Leaf) -and [IO.File]::Exists($target)) {
                        $selected = (Get-Item -LiteralPath $source -Force).FullName
                        if ([string]::Equals($selected, $target, [StringComparison]::Ordinal)) {
                            $sameConfig = $true
                        } elseif ([string]::Equals($selected, $target, [StringComparison]::OrdinalIgnoreCase)) {
                            # A case-sensitive directory can contain distinct files with case-only names.
                            $selectedHash = (Get-FileHash -LiteralPath $selected -ErrorAction Stop).Hash
                            $targetHash = (Get-FileHash -LiteralPath $target -ErrorAction Stop).Hash
                            if (-not $selectedHash -or -not $targetHash) { throw 'Cannot verify both CLI config hashes.' }
                            $sameConfig = $selectedHash -eq $targetHash
                        }
                    }
                    [Console]::Write($sameConfig)
                    """
                ) { result in
                    try result.requireSuccess()
                    return result.stdout != "True"
                }
            }
            if needsAuthCopy {
                // Record ownership before copying so a partial write can be removed.
                let filename = "config-\(UUID().uuidString).tmp"
                stagedAuth = filename
                try await Self.installCLIAuthFixture(into: cli, filename: filename)
            }
            if let source = cacheSource {
                try await cli.sh(
                    posix: """
                        if [ -n "${WENDY_AGENT_SOCKET:-}" ]; then
                          echo "ERROR: unset WENDY_AGENT_SOCKET when using an explicit device cache fixture." >&2
                          exit 1
                        fi
                        cp \(Self.shellQuote(source)) "$HOME/.wendy/devices.json"
                        """,
                    power: """
                        if ($env:WENDY_AGENT_SOCKET) {
                            Write-Error "unset WENDY_AGENT_SOCKET when using an explicit device cache fixture."
                            exit 1
                        }
                        Copy-Item -LiteralPath \(Self.powerShellQuote(source)) -Destination (Join-Path $env:HOME '.wendy/devices.json') -ErrorAction Stop
                        """
                )
            }
            let agent = try await WendyE2ESession.begin(
                for: agentMachine,
                workingDirectory: agentSandbox.workingDirectory,
                env: agentEnv,
                resetDirectoriesOnFirstCommand: resetDirectoriesOnFirstCommand,
                recorder: recorder
            )
            agentSession = agent

            if let stagedAuth {
                let source = WendyE2EEnvironment.cliAuthConfigPath ?? ""
                try await cli.sh(
                    posix: """
                        staged="$HOME/.wendy/\(stagedAuth)"
                        target="$HOME/.wendy/config.json"
                        if [ \(Self.shellQuote(source)) -ef "$target" ]; then
                          rm -f "$staged"
                        else
                          test ! -d "$target" && mv -f "$staged" "$target"
                        fi
                        """,
                    power: """
                        $staged = Join-Path $env:HOME '.wendy/\(stagedAuth)'
                        $target = Join-Path $env:HOME '.wendy/config.json'
                        if ([IO.File]::Exists($target)) {
                            # Keep existing links when the selected bytes are already in place.
                            $existingHash = (Get-FileHash -LiteralPath $target -ErrorAction Stop).Hash
                            if ($existingHash -eq (Get-FileHash -LiteralPath $staged -ErrorAction Stop).Hash) {
                                [IO.File]::Delete($staged)
                            } else {
                                [IO.File]::Replace($staged, $target, [NullString]::Value)
                            }
                        } else {
                            [IO.File]::Move($staged, $target)
                        }
                        """
                )
            }
            return (cli, agent)
        } catch {
            if let stagedAuth, let cliSession {
                do {
                    try await cliSession.sh(
                        posix: #"rm -f "$HOME/.wendy/\#(stagedAuth)""#,
                        power: """
                            try { [IO.File]::Delete((Join-Path $env:HOME '.wendy/\(stagedAuth)')) }
                            catch [IO.DirectoryNotFoundException] { exit 0 }
                            """
                    )
                } catch {
                    Issue.record("Failed to remove the staged CLI auth fixture: \(error)")
                }
            }
            try? await Self.tearDown(
                cli: cliSession,
                agent: agentSession
            )
            throw error
        }
    }

    private static func tearDown(
        cli: WendyE2ESession?,
        agent: WendyE2ESession?
    ) async throws {
        var firstError: (any Error)?

        if let agent {
            do {
                try await agent.end()
            } catch {
                firstError = firstError ?? error
            }
        }
        if let cli {
            do {
                try await cli.end()
            } catch {
                firstError = firstError ?? error
            }
        }

        if let firstError {
            throw firstError
        }
    }

    private struct RoleSandbox {
        let homeDirectory: String?
        let temporaryDirectory: String?
        let workingDirectory: String?
    }

    static func limitedAuthCopyCommand(
        tool: String,
        source: String,
        destination: String
    ) -> String {
        """
        set -eu
        tool=\(shellQuote(tool))
        if [ ! -x "$tool" ]; then
          echo 'ERROR: Swift limited-auth fixture tool is unavailable.' >&2
          exit 69
        fi
        exec "$tool" _limited-auth \(shellQuote(source)) \(shellQuote(destination))
        """
    }

    static func limitedAuthCopyPowerShellCommand(
        tool: String,
        source: String,
        destination: String
    ) -> String {
        """
        $tool = \(powerShellQuote(tool))
        if (-not (Test-Path -LiteralPath $tool -PathType Leaf)) {
          [Console]::Error.WriteLine('ERROR: Swift limited-auth fixture tool is unavailable.')
          exit 69
        }
        & $tool _limited-auth \(powerShellQuote(source)) \(powerShellQuote(destination))
        exit $LASTEXITCODE
        """
    }

    private static func installCLIAuthFixture(
        into cli: WendyE2ESession,
        filename: String = "config.json"
    ) async throws {
        let source = WendyE2EEnvironment.cliAuthConfigPath ?? ""
        if Self.requiresLimitedAuth {
            // Resolve the destination inside the sandbox. Check and copy as the original
            // CLI user so the validator can recognize that user's default credential file.
            let destination = try await cli.sh(
                posix: #"printf '%s/\#(filename)' "$WENDY_CONFIG_DIR""#,
                power: "[Console]::Write((Join-Path $env:WENDY_CONFIG_DIR '\(filename)'))"
            ) { result in
                try result.requireSuccess()
                return result.stdout
            }
            let executableName =
                cli.machine.os == .windows
                ? "swift-e2e-testing.exe" : "swift-e2e-testing"
            var tool: String?
            #if os(macOS) || os(Linux)
                if cli.machine.isLocal, cli.machine.os == .current,
                    let runner = try? WendyE2ESession.processRunnerPath()
                {
                    tool =
                        URL(fileURLWithPath: runner).deletingLastPathComponent()
                        .appendingPathComponent(executableName).path
                }
            #endif
            if let directory = WendyE2EEnvironment.cliTestingToolDirectory {
                tool =
                    URL(fileURLWithPath: directory, isDirectory: true)
                    .appendingPathComponent(executableName).path
            } else if !cli.machine.isLocal, let directory = WendyE2EEnvironment.cliBinDirectory {
                tool =
                    URL(fileURLWithPath: directory, isDirectory: true)
                    .appendingPathComponent(executableName).path
            }
            guard let tool, !tool.isEmpty else {
                throw NSError(
                    domain: "WendyE2ETests.LimitedAuth",
                    code: 69,
                    userInfo: [
                        NSLocalizedDescriptionKey: "Swift limited-auth fixture tool is unavailable."
                    ]
                )
            }
            try await WendyE2ESession.with(cli.machine) { caller in
                try await caller.sh(
                    posix: limitedAuthCopyCommand(
                        tool: tool,
                        source: source,
                        destination: destination
                    ),
                    power: limitedAuthCopyPowerShellCommand(
                        tool: tool,
                        source: source,
                        destination: destination
                    )
                )
            }
            return
        }
        try await cli.sh(
            posix: """
                auth_config_source=
                auth_config_source=\(Self.shellQuote(source))
                if [ -z "$auth_config_source" ] || [ ! -f "$auth_config_source" ]; then
                  echo "ERROR: authenticated Wendy E2E scenario requires a CLI auth fixture config. Run 'wendy auth login' or set WENDY_E2E_CLI_AUTH_CONFIG_PATH." >&2
                  exit 1
                fi
                if [ "$auth_config_source" -ef "$HOME/.wendy/config.json" ]; then
                  exit 0
                fi
                mkdir -p "$HOME/.wendy"
                auth_config_target="$HOME/.wendy/\(filename)"
                umask 077
                cp "$auth_config_source" "$auth_config_target" || exit $?
                chmod 600 "$auth_config_target" 2>/dev/null || true
                """,
            power: """
                $authConfigSource = \(Self.powerShellQuote(source))
                if (-not $authConfigSource -or -not (Test-Path -LiteralPath $authConfigSource -PathType Leaf)) {
                    Write-Error "authenticated Wendy E2E scenario requires a CLI auth fixture config. Run 'wendy auth login' or set WENDY_E2E_CLI_AUTH_CONFIG_PATH."
                    exit 1
                }
                $authConfigDirectory = Join-Path $env:HOME '.wendy'
                New-Item -ItemType Directory -Force -Path $authConfigDirectory | Out-Null
                $authConfigTarget = Join-Path $authConfigDirectory '\(filename)'
                if ($authConfigSource -ne $authConfigTarget) {
                    Copy-Item -LiteralPath $authConfigSource -Destination $authConfigTarget -Force -ErrorAction Stop
                }
                """
        )
    }

    private static func roleSandbox(
        role: String,
        runDirectory: String?,
        fallbackTestDirectory: String,
        testName: String,
        isolation: WendyE2EIsolation
    ) -> RoleSandbox {
        let roleDirectory: String?
        switch isolation {
        case .none:
            roleDirectory = nil
        case .perRun:
            roleDirectory = runDirectory ?? Self.path(Self.parentPath(fallbackTestDirectory), role)
        case .perTest:
            if let runDirectory {
                roleDirectory = Self.path(Self.parentPath(runDirectory), "tests", testName, role)
            } else {
                roleDirectory = Self.path(fallbackTestDirectory, role)
            }
        }

        guard let roleDirectory else {
            return RoleSandbox(
                homeDirectory: nil,
                temporaryDirectory: nil,
                workingDirectory: nil
            )
        }

        let homeDirectory = Self.path(roleDirectory, "home")
        return RoleSandbox(
            homeDirectory: homeDirectory,
            temporaryDirectory: Self.path(roleDirectory, "tmp"),
            workingDirectory: Self.path(homeDirectory, "work")
        )
    }

    private static func parentPath(_ path: String) -> String {
        var trimmed = path
        while trimmed.count > 1, Self.hasTrailingSeparator(trimmed) {
            trimmed.removeLast()
        }
        guard trimmed != "/", trimmed != "\\" else {
            return trimmed
        }
        guard let separatorIndex = trimmed.lastIndex(where: Self.isPathSeparator) else {
            return "."
        }
        if separatorIndex == trimmed.startIndex {
            return String(trimmed[...separatorIndex])
        }

        return String(trimmed[..<separatorIndex])
    }

    private static func roleBinDirectory(
        explicitDirectory: String?,
        runDirectory: String?,
        fallbackDirectory: String?
    ) -> String? {
        if let explicitDirectory {
            return explicitDirectory
        }
        guard let runDirectory else {
            return fallbackDirectory
        }

        return Self.path(runDirectory, "bin")
    }

    private static func path(_ first: String, _ rest: String...) -> String {
        let separator = Self.preferredSeparator(for: first)
        return rest.reduce(first) { path, component in
            let suffix = component.trimmingCharacters(in: CharacterSet(charactersIn: "/\\"))
            return Self.hasTrailingSeparator(path)
                ? "\(path)\(suffix)" : "\(path)\(separator)\(suffix)"
        }
    }

    private static func preferredSeparator(for path: String) -> String {
        path.contains("\\") && !path.contains("/") ? "\\" : "/"
    }

    private static func shellQuote(_ value: String) -> String {
        "'" + value.replacingOccurrences(of: "'", with: "'\\''") + "'"
    }

    private static func powerShellQuote(_ value: String) -> String {
        "'" + value.replacingOccurrences(of: "'", with: "''") + "'"
    }

    private static func hasTrailingSeparator(_ path: String) -> Bool {
        path.hasSuffix("/") || path.hasSuffix("\\")
    }

    private static func isPathSeparator(_ character: Character) -> Bool {
        character == "/" || character == "\\"
    }

    private static func roleEnvironment(
        sandbox: RoleSandbox,
        binDirectory: String?,
        machineOS: WendyE2EMachineOS
    ) -> [String: String] {
        var environment = [
            "WENDY_ANALYTICS": "false"
        ]
        if let homeDirectory = sandbox.homeDirectory {
            environment["HOME"] = homeDirectory
            environment["WENDY_CONFIG_DIR"] = Self.path(homeDirectory, ".wendy")
            if machineOS == .windows {
                environment["USERPROFILE"] = homeDirectory
                environment["APPDATA"] = Self.path(homeDirectory, "AppData", "Roaming")
                environment["LOCALAPPDATA"] = Self.path(homeDirectory, "AppData", "Local")
            }
        }
        if let temporaryDirectory = sandbox.temporaryDirectory {
            environment["TMPDIR"] = temporaryDirectory
            if machineOS == .windows {
                environment["TMP"] = temporaryDirectory
                environment["TEMP"] = temporaryDirectory
            }
        }
        if let binDirectory {
            let separator = machineOS == .windows ? ";" : ":"
            environment["PATH"] = "\(binDirectory)\(separator)$PATH"
        }
        return environment
    }

    static func repositoryRootDirectoryURL() -> URL {
        URL(fileURLWithPath: #filePath, isDirectory: false)
            .deletingLastPathComponent()  // Tests/WendyE2ETests
            .deletingLastPathComponent()  // Tests
            .deletingLastPathComponent()  // swift/WendyE2ETests
            .deletingLastPathComponent()  // swift
            .deletingLastPathComponent()  // repository root
    }
}
