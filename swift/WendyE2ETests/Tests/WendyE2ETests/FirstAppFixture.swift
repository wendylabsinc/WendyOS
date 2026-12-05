import Foundation
import Testing
import WendyE2ETesting

/// Local filesystem and process observations, never a replacement CLI.
/// Python 3 is already required by Scripts/E2ETest.sh.
enum FirstAppFixture {
    static let knownDefectsEnabled =
        ProcessInfo.processInfo.environment["WENDY_E2E_KNOWN_INIT_DEFECTS"] == "1"

    static let pythonWheelhouse = ProcessInfo.processInfo.environment["WENDY_E2E_PYTHON_WHEELHOUSE"]
        .flatMap { $0.isEmpty ? nil : $0 }

    static let manual = [
        "init", "--here", "--app-id", "first-app", "--target", "wendyos",
        "--language", "python", "--no-extra-entitlements", "--assistant", "skip",
        "--git-init", "no",
    ]

    static func requirePythonScaffoldTools(_ cli: WendyE2ESession) async throws {
        if cli.machine.os == .macOS || cli.machine.os == .linux {
            let probe = """
                python=$(command -v python3) || exit 127
                printf '%s\\n' "$python" && exec "$python" --version
                """
            let result: WendyE2EShellResult
            if FirstAppWorkspace.local(cli) {
                result = try await cli.run(
                    executable: "/bin/sh",
                    arguments: ["-c", probe],
                    timeoutSeconds: 10,
                    requireUTF8: true
                )
            } else {
                result = try await cli.sh(probe) { $0 }
            }
            let remedy = "Put Python 3.11+ first on the CLI machine PATH and rerun this spec."
            guard result.status.isSuccess else {
                throw AppTerminalError(
                    "Cannot run python3 --version on the CLI machine (\(result.status)). \(result.stderr) \(remedy)"
                )
            }
            let lines = result.normalizedStdout.split(separator: "\n")
            guard lines.count == 2, !lines[0].isEmpty,
                lines[1].hasPrefix("Python ")
            else {
                throw AppTerminalError(
                    "Unexpected python3 --version output on the CLI machine. \(remedy)"
                )
            }
            let version = lines[1].dropFirst("Python ".count)
            let fields = version.split(separator: ".", omittingEmptySubsequences: false)
            guard fields.count >= 2, let major = Int(fields[0]), let minor = Int(fields[1]),
                major > 3 || (major == 3 && minor >= 11)
            else {
                throw AppTerminalError(
                    "First-app Python scaffold fixture requires Python 3.11+ (tomllib); found \(version) at \(lines[0]). \(remedy)"
                )
            }
            return
        }
        let result = try await python(
            cli,
            """
            import sys
            if sys.version_info < (3, 11):
                sys.stderr.write('First-app Python scaffold fixture requires Python 3.11+ (tomllib); '
                                 'found ' + sys.version.split()[0] + ' at ' + sys.executable + '. '
                                 'Put Python 3.11+ first on the CLI machine PATH and rerun this spec.\\n')
                sys.exit(1)
            """
        )
        try #require(result.status.isSuccess, "\(result.stderr)")
    }

    static func run(
        _ cli: WendyE2ESession,
        _ arguments: [String],
        succeeds: Bool = true,
        configDirectory: URL? = nil,
        optimizer: Bool = false
    ) async throws -> WendyE2EShellResult {
        let home = try #require(cli.env["HOME"], "Requires per-test sandbox HOME")
        try #require(cli.workingDirectory?.hasPrefix(home) == true)
        let result: WendyE2EShellResult
        if FirstAppWorkspace.local(cli) {
            // The owned runner provides closed stdin and separately captured stdout and stderr.
            let command =
                (optimizer ? "umask 022; " : "")
                + #"config=$1; shift; exec /usr/bin/env -i HOME="$HOME" PATH="$PATH" GOCOVERDIR="${GOCOVERDIR-}" TMPDIR="${TMPDIR:-/tmp}" WENDY_CONFIG_DIR="$config" WENDY_ANALYTICS=false WENDY_NO_UPDATE_CHECK=1 WENDY_SECRET_STORE=file CI=1 NO_COLOR=1 wendy "$@""#
            result = try await cli.run(
                executable: "/bin/sh",
                arguments: ["-c", command, "first-app", configDirectory?.path ?? home + "/.wendy"]
                    + arguments,
                timeoutSeconds: optimizer ? 10 : 15
            )
            try #require(!result.timedOut && result.status.exitCode != nil)
        } else {
            try #require(configDirectory == nil, "Authoring config is local to the POSIX CLI")
            result = try await runOnCLIHost(cli, arguments, selectNative: true)
        }
        #expect(result.status.isSuccess == succeeds, "\(arguments): \(result.readableStderr)")
        #expect(!result.stderr.contains("could not open a new TTY"))
        #expect(!result.stdout.contains("\u{1B}"))
        #expect(!result.stderr.contains("\u{1B}"))
        return result
    }

    static func runUsingPython(
        _ cli: WendyE2ESession,
        _ arguments: [String]
    ) async throws -> WendyE2EShellResult {
        try await runOnCLIHost(cli, arguments, selectNative: false)
    }

    private static func runOnCLIHost(
        _ cli: WendyE2ESession,
        _ arguments: [String],
        selectNative: Bool
    ) async throws -> WendyE2EShellResult {
        // An absent answer must fail rather than read the agent's terminal.
        // A timeout is always an assertion failure, including in negative specs.
        let script = """
            import os, shutil, subprocess, sys
            keep = ['HOME', 'PATH', 'GOCOVERDIR', 'TMPDIR', 'TEMP', 'TMP', 'USERPROFILE', 'APPDATA', 'LOCALAPPDATA', 'SystemRoot']
            env = {k: os.environ[k] for k in keep if k in os.environ}
            env.update(WENDY_CONFIG_DIR=os.path.join(env['HOME'], '.wendy'), WENDY_ANALYTICS='false',
                       WENDY_NO_UPDATE_CHECK='1', WENDY_SECRET_STORE='file', CI='1', NO_COLOR='1')
            try:
                result = subprocess.run([shutil.which('wendy')] + sys.argv[1:], env=env,
                                        stdin=subprocess.DEVNULL, capture_output=True, timeout=15)
            except subprocess.TimeoutExpired:
                sys.stderr.write('FIRST_APP_COMMAND_TIMED_OUT')
                sys.exit(124)
            sys.stdout.buffer.write(result.stdout)
            sys.stderr.buffer.write(result.stderr)
            sys.exit(result.returncode)
            """
        let result = try await authoringCommand(
            cli,
            fallback: script,
            arguments: arguments,
            native: selectNative ? ["run"] + arguments : nil
        )
        try #require(!result.stderr.contains("FIRST_APP_COMMAND_TIMED_OUT"))
        return result
    }

    static func scaffoldPython(
        _ cli: WendyE2ESession,
        _ script: String
    ) async throws -> WendyE2EShellResult {
        if FirstAppWorkspace.local(cli) {
            return try await cli.run(
                executable: "/usr/bin/env",
                arguments: ["python3", "-c", script],
                timeoutSeconds: 60,
                requireUTF8: true
            )
        }
        return try await python(cli, script)
    }

    static func python(
        _ cli: WendyE2ESession,
        _ script: String,
        arguments: [String] = []
    ) async throws -> WendyE2EShellResult {
        try await authoringCommand(cli, fallback: script, arguments: arguments, native: nil)
    }

    static func authoringCommand(
        _ cli: WendyE2ESession,
        fallback script: String,
        arguments: [String] = [],
        native: [String]?
    ) async throws -> WendyE2EShellResult {
        let fallback =
            "python3 -c "
            + ([script] + arguments).map(LocalCLIAssertions.quote).joined(separator: " ")
        let posix =
            native.map {
                targetCommand(
                    cli,
                    command: "_first-app-authoring",
                    capability: $0.first == "package"
                        ? "first-app-package-v1" : "first-app-authoring-v1",
                    arguments: $0,
                    fallback: fallback
                )
            } ?? fallback
        let result = try await cli.sh(
            posix: posix,
            power: "python -c "
                + ([script] + arguments).map(LocalCLIAssertions.powerQuote).joined(separator: " ")
        ) { $0 }
        if native != nil { try #require(!result.stderr.contains("FIRST_APP_FIXTURE_ERROR")) }
        return result
    }

    static func object(_ text: String) throws -> [String: Any] {
        try #require(try JSONSerialization.jsonObject(with: Data(text.utf8)) as? [String: Any])
    }

    static func manifest(
        _ cli: WendyE2ESession,
        path: String = "wendy.json"
    ) async throws -> [String: Any] {
        try object(try await FirstAppWorkspace.read(cli, path: path))
    }

    static func snapshot(_ cli: WendyE2ESession) async throws -> String {
        #if os(macOS) || os(Linux)
            if FirstAppWorkspace.local(cli) { return try await FirstAppWorkspace.snapshot(cli) }
        #endif
        let legacy = """
            import hashlib, json, os, pathlib, stat
            tree = {}
            for root, dirs, files in os.walk('.', followlinks=False):
                for name in dirs + files:
                    p = pathlib.Path(root, name)
                    mode = p.lstat().st_mode
                    value = ['link', os.readlink(p)] if p.is_symlink() else (
                        ['directory'] if p.is_dir() else ['file', hashlib.sha256(p.read_bytes()).hexdigest()])
                    tree[p.as_posix()] = [stat.S_IMODE(mode), value]
            print(json.dumps(tree, sort_keys=True))
            """
        let result = try await cli.sh(
            posix: targetCommand(
                cli,
                command: "_first-app-snapshot",
                capability: "first-app-snapshot-v1",
                arguments: [],
                fallback: "python3 -c " + LocalCLIAssertions.quote(legacy)
            ),
            power: "python -c " + LocalCLIAssertions.powerQuote(legacy)
        ) { $0 }
        try result.requireSuccess()
        return result.stdout
    }

    private static func targetCommand(
        _ cli: WendyE2ESession,
        command: String,
        capability: String,
        arguments: [String],
        fallback: String
    ) -> String {
        guard !cli.machine.isLocal, cli.machine.os == .linux || cli.machine.os == .macOS,
            let bin = WendyE2EEnvironment.cliBinDirectory, !bin.isEmpty,
            let home = cli.env["HOME"], cli.workingDirectory == home + "/work"
        else { return fallback }
        let tool = LocalCLIAssertions.quote(bin + "/swift-e2e-testing")
        let runner = LocalCLIAssertions.quote(bin + "/wendy-e2e-process")
        let processCheck =
            command == "_first-app-authoring"
            ? " && " + runner + " --exec-environment 0 /bin/sh -c 'exit 0' >/dev/null 2>&1" : ""
        let probe =
            switch capability {
            case "first-app-package-v1": "--package-capability"
            case "first-app-manifest-mode-v1": "--manifest-mode --capability"
            default: "--capability"
            }
        let argv = arguments.map(LocalCLIAssertions.quote).joined(separator: " ")
        return """
            if [ -x \(tool) ] && [ -x \(runner) ] &&
               capability=$(\(tool) \(command) \(probe) 2>/dev/null) &&
               [ "$capability" = \(capability) ]\(processCheck); then
                exec \(tool) \(command) \(argv)
            fi
            exec \(fallback)
            """
    }

    static func validate(
        _ cli: WendyE2ESession,
        path: String = "wendy.json",
        configDirectory: URL? = nil,
        optimizer: Bool = false
    ) async throws {
        let result = try await run(
            cli,
            ["project", "validate", path, "--json"],
            configDirectory: configDirectory
        )
        let summary = try object(result.stdout)
        try result.requireSuccess()
        try #require(summary["valid"] as? Bool == true && summary["error"] == nil)
        #expect((summary["path"] as? String)?.hasSuffix("wendy.json") == true)
    }

    static let project = #"""
        {
          "appId": "first-app", "version": "0.1.0", "platform": "linux", "language": "python",
          "env": {"KEEP": "original"},
          "entitlements": [{"type":"network","mode":"host"}],
          "readiness": {"tcpSocket":{"port":3001},"timeoutSeconds":10},
          "hooks": {"postStart":{"openURL":"http://${WENDY_HOSTNAME}:3001"}},
          "services": {"worker":{"context":".","env":{"WORKER":"original"},"entitlements":[{"type":"audio"}]}},
          "future": {"counter":9007199254740993,"nested":[true,{"text":"keep exactly"}]}
        }
        """#

    // Keep unbalanced JSON outside the test declaration: the reference reader
    // counts literal braces when locating the end of a test body.
    static let invalidManifests = [
        ("{", "valid JSON"), ("[]", "JSON object"),
        (#"{"appId":""}"#, "appId"),
        (
            #"{"appId":"first-app","entitlements":[{"type":"persist","name":"data","path":"relative"}]}"#,
            "path"
        ),
        (#"{"appId":"first-app","entitlements":[{"type":"http","port":70000}]}"#, "port"),
    ]

    static func prepareProject(_ cli: WendyE2ESession) async throws {
        try await FirstAppWorkspace.write(cli, path: "wendy.json", text: project + "\n")
        try await FirstAppWorkspace.write(
            cli,
            path: "notes.txt",
            text: "Keep my source and instructions.\n"
        )
        try await cli.sh(
            posix: "chmod 640 wendy.json",
            power: "$null = Get-Item -LiteralPath 'wendy.json'"
        )
        try await validate(cli)
    }

    static func editSummary(
        _ result: WendyE2EShellResult,
        saved: Bool,
        dryRun: Bool
    ) throws -> [[String: Any]] {
        let summary = try object(result.stdout)
        #expect(summary["saved"] as? Bool == saved)
        #expect(summary["dryRun"] as? Bool == dryRun)
        #expect((summary["path"] as? String)?.hasSuffix("wendy.json") == true)
        return try #require(summary["changes"] as? [[String: Any]])
    }

    static func sameManifest(_ cli: WendyE2ESession, _ expected: [String: Any]) async throws {
        #expect(try await manifest(cli) as NSDictionary == expected as NSDictionary)
        #expect(
            try await FirstAppWorkspace.read(cli, path: "notes.txt")
                == "Keep my source and instructions.\n"
        )
        if cli.machine.os != .windows {
            #if os(macOS) || os(Linux)
                if FirstAppWorkspace.local(cli) {
                    #expect(
                        try await FirstAppWorkspace.regularMode(cli, name: "wendy.json") == 0o640
                    )
                    return
                }
            #endif
            let legacy = "import os, stat; print(stat.S_IMODE(os.stat('wendy.json').st_mode))"
            let permissions = try await cli.sh(
                posix: targetCommand(
                    cli,
                    command: "_first-app-snapshot",
                    capability: "first-app-manifest-mode-v1",
                    arguments: ["--manifest-mode"],
                    fallback: "python3 -c " + LocalCLIAssertions.quote(legacy)
                ),
                power: "python -c " + LocalCLIAssertions.powerQuote(legacy)
            ) { $0 }
            try permissions.requireSuccess()
            #expect(permissions.normalizedStdout == "416\n")  // 0640
        }
    }
}
