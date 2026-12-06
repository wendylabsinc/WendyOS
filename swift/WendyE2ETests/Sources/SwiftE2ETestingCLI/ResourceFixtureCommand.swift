import ArgumentParser
import Foundation
import WendyE2ETesting
import WendyE2EWorkspace

#if os(Windows)
    @preconcurrency import WinSDK
#elseif os(macOS)
    import Darwin
#elseif os(Linux)
    import Glibc
#endif

struct ResourceFixtureCommand: AsyncParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "_resource-fixture",
        shouldDisplay: false
    )

    @Argument var action: String?
    @Argument var fixture: String?
    @Argument var app: String?
    @Argument var device: String?
    @Option(name: .long) var owner: String?
    @Option(name: .long) var repository: String?
    @Flag(name: .long) var capability = false

    mutating func run() async throws {
        if capability {
            print("resource-fixture-v1")
            return
        }

        guard let action, let fixture, let app, let device, let owner, let repository else {
            throw ValidationError("Expected an action, fixture, app, device, owner and repository")
        }
        guard ProcessInfo.processInfo.environment["WENDY_AGENT_SOCKET"].map(\.isEmpty) ?? true
        else { throw ValidationError("Unset the CLI host socket override") }

        let project = try ResourceFixtureProject(
            action: action,
            fixture: fixture,
            app: app,
            device: device,
            owner: owner,
            repository: repository,
            workingDirectory: FileManager.default.currentDirectoryPath
        )
        let addresses = try PhysicalResourceTarget.addresses(device)

        switch action {
        case "target":
            print(String(decoding: try JSONEncoder().encode(addresses), as: UTF8.self))
        case "prepare":
            try project.prepare(addresses: addresses)
            print("prepared")
        case "authorize":
            print(try project.authorize(addresses: addresses) ? "owned" : "unclaimed")
        case "run":
            guard try project.authorize(addresses: addresses) else {
                throw ValidationError("Missing resource fixture ownership for attached run")
            }
            try await runAttached(project: project, device: device)
        case "remove":
            try await remove(project: project, app: app, device: device)
        case "cleanup":
            guard try project.authorize(addresses: addresses) else {
                throw ValidationError("Missing resource fixture ownership for cleanup")
            }
            print("clean")
        case "release":
            try project.release(addresses: addresses)
            print("released")
        default:
            throw ValidationError("Unknown resource fixture action: \(action)")
        }
    }

    private func runAttached(project: ResourceFixtureProject, device: String) async throws {
        let arguments = [
            "run", "--device", device, "--prefix", project.project.path, "--no-restart",
            "--skip-cloud-registration",
        ]
        print("Running \(arguments)")
        try await runWendy(arguments, timeoutSeconds: 240, killDescendantsOnExit: true)
    }

    private func remove(
        project: ResourceFixtureProject,
        app: String,
        device: String
    ) async throws {
        _ = try project.authorize(addresses: try PhysicalResourceTarget.addresses(device))
        let arguments = [
            "--json", "--device", device, "device", "apps", "remove", app, "--force", "--cleanup",
        ]
        print("Running \(arguments)")
        try await runWendy(arguments, timeoutSeconds: 30, killDescendantsOnExit: false)
    }

    private func runWendy(
        _ arguments: [String],
        timeoutSeconds: Int,
        killDescendantsOnExit: Bool
    ) async throws {
        #if os(Windows)
            var environment = ProcessInfo.processInfo.environment
            environment["WENDY_RUN_NO_CLOUD_FALLBACK"] = "1"
            environment["NO_COLOR"] = "1"
            try runWindowsWendy(
                arguments,
                environment: environment,
                timeoutSeconds: timeoutSeconds,
                killDescendantsOnExit: killDescendantsOnExit
            )
        #elseif os(macOS) || os(Linux)
            let result = try await WendyE2ESession.with(.current) { session in
                try await session.run(
                    executable: "/usr/bin/env",
                    arguments: ["WENDY_RUN_NO_CLOUD_FALLBACK=1", "NO_COLOR=1", "wendy"]
                        + arguments,
                    timeoutSeconds: timeoutSeconds
                )
            }
            if !result.stdout.isEmpty {
                FileHandle.standardOutput.write(Data(result.stdout.utf8))
            }
            if !result.stderr.isEmpty {
                FileHandle.standardError.write(Data(result.stderr.utf8))
            }
            try result.requireSuccess()
        #else
            throw ValidationError("Resource fixture execution is unsupported on this host")
        #endif
    }

    #if os(Windows)
        private func runWindowsWendy(
            _ arguments: [String],
            environment: [String: String],
            timeoutSeconds: Int,
            killDescendantsOnExit: Bool
        ) throws {
            if killDescendantsOnExit { try attachCurrentProcessToKillOnCloseJob() }

            let process = Process()
            process.executableURL = try wendyExecutable(in: environment)
            process.arguments = arguments
            process.environment = environment
            process.currentDirectoryURL = URL(
                fileURLWithPath: FileManager.default.currentDirectoryPath,
                isDirectory: true
            )
            process.standardInput = FileHandle.nullDevice
            process.standardOutput = FileHandle.standardOutput
            process.standardError = FileHandle.standardError

            let terminated = DispatchSemaphore(value: 0)
            process.terminationHandler = { _ in terminated.signal() }
            try process.run()
            guard terminated.wait(timeout: .now() + .seconds(timeoutSeconds)) == .success else {
                process.terminate()
                process.waitUntilExit()
                throw ValidationError("Attached wendy run exceeded \(timeoutSeconds) seconds")
            }
            guard process.terminationReason == .exit, process.terminationStatus == 0 else {
                throw ValidationError("wendy exited with status \(process.terminationStatus)")
            }
            // The Job Object handle deliberately remains open until this helper exits.
            // Windows then closes it and terminates any descendants left by Wendy.
        }

        private func wendyExecutable(in environment: [String: String]) throws -> URL {
            if let directory = environment["WENDY_E2E_CLI_BIN_DIR"] {
                let candidate = URL(fileURLWithPath: directory, isDirectory: true)
                    .appendingPathComponent("wendy.exe")
                if FileManager.default.isExecutableFile(atPath: candidate.path) { return candidate }
            }
            let path = environment["PATH"] ?? ""
            for directory in path.split(separator: ";", omittingEmptySubsequences: true) {
                let candidate = URL(fileURLWithPath: String(directory), isDirectory: true)
                    .appendingPathComponent("wendy.exe")
                if FileManager.default.isExecutableFile(atPath: candidate.path) { return candidate }
            }
            throw ValidationError("wendy.exe was not found on the CLI host PATH")
        }

        private func attachCurrentProcessToKillOnCloseJob() throws {
            guard let job = CreateJobObjectW(nil, nil) else {
                throw ValidationError("Could not create the resource fixture Job Object")
            }
            var limits = JOBOBJECT_EXTENDED_LIMIT_INFORMATION()
            limits.BasicLimitInformation.LimitFlags = DWORD(0x2000)
            let configured = withUnsafeMutablePointer(to: &limits) {
                SetInformationJobObject(
                    job,
                    JOBOBJECTINFOCLASS(9),
                    $0,
                    DWORD(MemoryLayout<JOBOBJECT_EXTENDED_LIMIT_INFORMATION>.size)
                )
            }
            guard configured != FALSE else {
                _ = CloseHandle(job)
                throw ValidationError("Could not enable kill-on-close for the resource fixture")
            }
            guard AssignProcessToJobObject(job, GetCurrentProcess()) != FALSE else {
                _ = CloseHandle(job)
                throw ValidationError("Could not assign the resource fixture to its Job Object")
            }
            // Intentionally keep this raw handle open until process exit. Closing it here
            // would terminate this helper before it can return its result to the test.
        }
    #endif
}

struct ResourceFixtureProject {
    struct Owner: Codable, Equatable {
        let token: String
        let target: Target
    }

    struct Target: Codable, Equatable {
        let app: String
        let fixture: String
        let device: String
        let managed: Bool
        let addresses: [String]

        init(app: String, fixture: String, device: String, addresses: [String]) {
            self.app = app
            self.fixture = fixture
            self.device = device
            self.managed = false
            self.addresses = addresses
        }

        init(from decoder: any Decoder) throws {
            var values = try decoder.unkeyedContainer()
            app = try values.decode(String.self)
            fixture = try values.decode(String.self)
            device = try values.decode(String.self)
            managed = try values.decode(Bool.self)
            addresses = try values.decode([String].self)
            guard values.isAtEnd else {
                throw DecodingError.dataCorruptedError(
                    in: values,
                    debugDescription: "Unexpected resource target fields"
                )
            }
        }

        func encode(to encoder: any Encoder) throws {
            var values = encoder.unkeyedContainer()
            try values.encode(app)
            try values.encode(fixture)
            try values.encode(device)
            try values.encode(managed)
            try values.encode(addresses)
        }
    }

    let action: String
    let fixture: String
    let app: String
    let device: String
    let token: String
    let repository: URL
    let directory: URL
    let project: URL

    init(
        action: String,
        fixture: String,
        app: String,
        device: String,
        owner: String,
        repository: String,
        workingDirectory: String
    ) throws {
        guard
            ["target", "prepare", "authorize", "run", "remove", "cleanup", "release"]
                .contains(action)
        else { throw ValidationError("Unknown resource fixture action: \(action)") }
        guard ["python-resources", "python-multiservice-resources"].contains(fixture) else {
            throw ValidationError("Unknown resource fixture: \(fixture)")
        }
        let suffix = String(app.dropFirst("e2e-res-".count))
        guard app.hasPrefix("e2e-res-"),
            UUID(uuidString: suffix)?.uuidString.lowercased() == suffix
        else { throw ValidationError("Invalid resource fixture identity") }
        guard owner.utf8.count == 32,
            owner.utf8.allSatisfy({
                (48...57).contains($0) || (97...102).contains($0)
            })
        else { throw ValidationError("Invalid resource fixture acquisition token") }

        self.action = action
        self.fixture = fixture
        self.app = app
        self.device = device
        self.token = owner
        self.repository = URL(fileURLWithPath: repository, isDirectory: true)
        self.directory = URL(fileURLWithPath: workingDirectory, isDirectory: true)
            .appendingPathComponent(app, isDirectory: true)
        self.project = self.directory.appendingPathComponent("project", isDirectory: true)
    }

    func prepare(addresses: [String]) throws {
        let owner = Owner(
            token: token,
            target: Target(app: app, fixture: fixture, device: device, addresses: addresses)
        )
        try claim(owner: owner)

        let source = repository.appendingPathComponent(".github/ci-tests", isDirectory: true)
            .appendingPathComponent(fixture, isDirectory: true)
        try FileManager.default.copyItem(at: source, to: project)
        let manifest = project.appendingPathComponent("wendy.json")
        let bytes = try Data(contentsOf: manifest)
        guard var object = try JSONSerialization.jsonObject(with: bytes) as? [String: Any],
            object["appId"] as? String == "sh.wendy.ci." + fixture
        else { throw ValidationError("Unexpected source fixture manifest") }
        object["appId"] = app
        var updated = try JSONSerialization.data(withJSONObject: object, options: [.prettyPrinted])
        updated.append(0x0A)
        try updated.write(to: manifest, options: .atomic)
    }

    private func claim(owner: Owner) throws {
        #if !os(Windows)
            var blocked = sigset_t()
            sigemptyset(&blocked)
            for signal in [SIGTERM, SIGINT, SIGHUP] { sigaddset(&blocked, signal) }
            var previous = sigset_t()
            guard pthread_sigmask(SIG_BLOCK, &blocked, &previous) == 0 else {
                throw ValidationError("Could not protect resource fixture ownership creation")
            }
            defer { _ = pthread_sigmask(SIG_SETMASK, &previous, nil) }
        #endif

        var attributes: [FileAttributeKey: Any] = [:]
        #if !os(Windows)
            attributes[.posixPermissions] = 0o700
        #endif
        try FileManager.default.createDirectory(
            at: directory,
            withIntermediateDirectories: false,
            attributes: attributes
        )
        do {
            let receipt = try JSONEncoder().encode(owner)
            guard
                FileManager.default.createFile(
                    atPath: directory.appendingPathComponent("owner.json").path,
                    contents: receipt
                )
            else { throw ValidationError("Could not create the resource ownership receipt") }
        } catch {
            try? FileManager.default.removeItem(at: directory)
            throw error
        }
    }

    func authorize(addresses: [String]) throws -> Bool {
        let receipt = directory.appendingPathComponent("owner.json")
        if action == "authorize"
            && (isSymbolicLink(directory) || !isRegularFile(receipt))
        {
            return false
        }
        guard !isSymbolicLink(directory), !isSymbolicLink(receipt) else {
            throw ValidationError("Unexpected fixture symlink")
        }
        let bytes = try Data(contentsOf: receipt)
        let root = try JSONSerialization.jsonObject(with: bytes)
        guard let object = root as? [String: Any], Set(object.keys) == ["token", "target"] else {
            throw ValidationError("Fixture ownership changed")
        }
        let recorded = try JSONDecoder().decode(Owner.self, from: bytes)
        if action == "authorize", recorded.token != token { return false }
        let expected = Owner(
            token: token,
            target: Target(app: app, fixture: fixture, device: device, addresses: addresses)
        )
        guard recorded == expected else { throw ValidationError("Fixture ownership changed") }
        return true
    }

    func release(addresses: [String]) throws {
        guard try authorize(addresses: addresses) else {
            throw ValidationError("Missing resource fixture ownership for release")
        }
        try FileManager.default.removeItem(at: directory)
    }

    private func isSymbolicLink(_ url: URL) -> Bool {
        (try? url.resourceValues(forKeys: [.isSymbolicLinkKey]).isSymbolicLink) == true
    }

    private func isRegularFile(_ url: URL) -> Bool {
        guard let values = try? url.resourceValues(forKeys: [.isRegularFileKey]) else {
            return false
        }
        return values.isRegularFile == true
    }
}
