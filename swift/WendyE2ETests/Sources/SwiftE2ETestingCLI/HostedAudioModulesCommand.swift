import ArgumentParser
import Crypto
import Foundation
import WendyE2ETesting

#if os(Linux)
    import Glibc
#elseif os(macOS)
    import Darwin
#endif

struct HostedAudioModulesCommand: AsyncParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "hosted-audio-modules-prepare",
        abstract: "Prepare exact-source ALSA modules for hosted media regressions.",
        shouldDisplay: false
    )

    func run() async throws {
        #if os(Linux) || os(macOS)
            let runtime = HostedAudioModulesRuntime(
                environment: ProcessInfo.processInfo.environment
            )
            try runtime.checkHost()

            let session = try await WendyE2ESession.begin(for: .current)
            try await runtime.prepare(session: session)
        #else
            throw HostedAudioModulesFailure.invalid("Audio module preparation requires Linux")
        #endif
    }
}

struct HostedAudioModulePin: Equatable, Sendable {
    let release: String
    let source: String
    let version: String
    let patchSize: Int64
    let patchSHA256: String
    let buildSoundcore: Bool

    var package: String { "linux-modules-\(release)" }

    var archivePins: [HostedAudioArchivePin] {
        [
            HostedAudioArchivePin(
                name: "\(source)_7.0.0.orig.tar.gz",
                size: 254_937_830,
                sha256: "c6343795c8c7e4feff55f5b309365c8e0eaf49cd6abcb412e32315313f149536"
            ),
            HostedAudioArchivePin(
                name: "\(source)_\(version).diff.gz",
                size: patchSize,
                sha256: patchSHA256
            ),
        ]
    }
}

struct HostedAudioArchivePin: Equatable, Sendable {
    let name: String
    let size: Int64
    let sha256: String
}

struct HostedAudioTarMember: Equatable, Sendable {
    let kind: Character
    let path: String
}

enum HostedAudioDownloadDisposition: Equatable {
    case verify
    case tryNextLocation
    case unavailable
}

enum HostedAudioModulesContract {
    static let pins: [String: HostedAudioModulePin] = [
        "7.0.0-1017-azure": HostedAudioModulePin(
            release: "7.0.0-1017-azure",
            source: "linux-azure-7.0",
            version: "7.0.0-1017.17~24.04.1",
            patchSize: 4_121_122,
            patchSHA256: "067230d08d88c8cb4218a9b154c78d060b61ec925961cc08db1e42af07a26635",
            buildSoundcore: true
        ),
        "7.0.0-1014-aws": HostedAudioModulePin(
            release: "7.0.0-1014-aws",
            source: "linux-aws-7.0",
            version: "7.0.0-1014.14~24.04.1",
            patchSize: 5_011_007,
            patchSHA256: "9742a626b2eb81b9fd8ae9e083b4b4c4c96f161c021bd6f838273ea0a95ef581",
            buildSoundcore: false
        ),
    ]

    static let modules = ["soundcore", "snd", "snd-timer", "snd-pcm", "snd-aloop"]
    static let configuration: [(String, String)] = [
        ("SOUND", "m"),
        ("SND", "m"),
        ("SND_TIMER", "m"),
        ("SND_PCM", "m"),
        ("SND_ALOOP", "m"),
        ("SND_PCM_TIMER", "y"),
        ("SND_PROC_FS", "y"),
        ("SND_VERBOSE_PROCFS", "y"),
    ]

    static func permitsHostedPreparation(
        environment: [String: String],
        isLinux: Bool,
        effectiveUID: UInt32
    ) -> Bool {
        environment["GITHUB_ACTIONS"] == "true"
            && environment["RUNNER_ENVIRONMENT"] == "github-hosted"
            && isLinux
            && effectiveUID != 0
    }

    static func validateHeaders(
        headers: URL,
        release: String,
        machine: String,
        version: String
    ) throws -> HostedAudioModulePin {
        guard let pin = pins[release], machine == "x86_64", version == pin.version else {
            throw HostedAudioModulesFailure.invalid(
                "No audited ALSA module source for \(release)/\(machine)/\(version); update the exact-source pin"
            )
        }
        let kernelRelease = try String(
            contentsOf: headers.appendingPathComponent("include/config/kernel.release"),
            encoding: .utf8
        ).trimmingCharacters(in: .whitespacesAndNewlines)
        guard kernelRelease == release else {
            throw HostedAudioModulesFailure.invalid(
                "Installed headers do not match the running kernel"
            )
        }
        let config = Set(
            try String(contentsOf: headers.appendingPathComponent(".config"), encoding: .utf8)
                .components(separatedBy: .newlines)
        )
        let expectedSound = pin.buildSoundcore ? "# CONFIG_SOUND is not set" : "CONFIG_SOUND=m"
        guard config.contains(expectedSound),
            pin.buildSoundcore || config.contains("# CONFIG_SND is not set")
        else {
            throw HostedAudioModulesFailure.invalid(
                "Kernel sound configuration differs from the audited source"
            )
        }
        guard config.contains("CONFIG_MODULES=y"), config.contains("CONFIG_MODVERSIONS=y") else {
            throw HostedAudioModulesFailure.invalid(
                "Kernel module loading and symbol version checks must be enabled"
            )
        }
        guard !config.contains("CONFIG_MODULE_SIG_FORCE=y") else {
            throw HostedAudioModulesFailure.invalid(
                "Kernel requires signed modules; unsigned fixture modules cannot be used"
            )
        }
        let symbols = headers.appendingPathComponent("Module.symvers")
        guard (try symbols.resourceValues(forKeys: [.fileSizeKey]).fileSize ?? 0) > 0 else {
            throw HostedAudioModulesFailure.invalid("Matching kernel symbol versions are missing")
        }
        return pin
    }

    static func verifyArchive(_ file: URL, pin: HostedAudioArchivePin) throws {
        let attributes = try FileManager.default.attributesOfItem(atPath: file.path)
        guard let size = (attributes[.size] as? NSNumber)?.int64Value, size == pin.size else {
            throw HostedAudioModulesFailure.invalid(
                "Ubuntu source checksum/size mismatch: \(pin.name)"
            )
        }
        let handle = try FileHandle(forReadingFrom: file)
        defer { try? handle.close() }
        var digest = SHA256()
        while let chunk = try handle.read(upToCount: 1024 * 1024), !chunk.isEmpty {
            digest.update(data: chunk)
        }
        let actual = digest.finalize().map { String(format: "%02x", $0) }.joined()
        guard actual == pin.sha256 else {
            throw HostedAudioModulesFailure.invalid(
                "Ubuntu source checksum/size mismatch: \(pin.name)"
            )
        }
    }

    static func requiredModules(for pin: HostedAudioModulePin) -> [String] {
        pin.buildSoundcore ? modules : Array(modules.dropFirst())
    }

    static func buildArguments(headers: URL, sound: URL, pin: HostedAudioModulePin) -> [String] {
        let config = configuration.filter { pin.buildSoundcore || $0.0 != "SOUND" }
        let definitions = config.map { key, value in
            "-DCONFIG_\(key)\(value == "m" ? "_MODULE" : "")=1"
        }
        return [
            "-j2", "-C", headers.path, "M=\(sound.path)", "CC=x86_64-linux-gnu-gcc-13",
        ] + config.map { "CONFIG_\($0.0)=\($0.1)" }
            + (pin.buildSoundcore ? [] : ["CONFIG_SOUND="])
            + ["KCFLAGS=" + definitions.joined(separator: " "), "modules"]
    }

    static func selectedSoundPatch(_ diff: String, pin: HostedAudioModulePin) throws -> String {
        let marker = "--- \(pin.source)-7.0.0.orig/sound/"
        let prefix = NSRegularExpression.escapedPattern(for: "--- \(pin.source)-7.0.0")
        let expression = try NSRegularExpression(pattern: "(?m)^\(prefix)(?:\\.orig)?/")
        let source = diff as NSString
        let matches = expression.matches(
            in: diff,
            range: NSRange(location: 0, length: source.length)
        )
        guard !matches.isEmpty else {
            throw HostedAudioModulesFailure.invalid("Ubuntu patchset contains no sound patches")
        }
        var ranges: [NSRange] = []
        var start = 0
        for match in matches {
            if match.range.location > start {
                ranges.append(NSRange(location: start, length: match.range.location - start))
            }
            start = match.range.location
        }
        if start < source.length {
            ranges.append(NSRange(location: start, length: source.length - start))
        }
        let selected = ranges.map { source.substring(with: $0) }.filter { $0.hasPrefix(marker) }
        guard !selected.isEmpty else {
            throw HostedAudioModulesFailure.invalid("Ubuntu patchset contains no sound patches")
        }
        return selected.joined()
    }

    static func validateTarListing(_ listing: String) throws -> [HostedAudioTarMember] {
        var members: [HostedAudioTarMember] = []
        var seen = Set<String>()
        for line in listing.split(separator: "\n", omittingEmptySubsequences: true).map(String.init)
        {
            let columns = line.split(
                maxSplits: 5,
                omittingEmptySubsequences: true,
                whereSeparator: \.isWhitespace
            )
            guard columns.count == 6, let kind = columns[0].first else {
                throw HostedAudioModulesFailure.invalid("Unexpected tar listing")
            }
            let path = String(columns[5]).trimmingCharacters(in: .whitespaces)
            let normalizedPath = path.hasSuffix("/") ? String(path.dropLast()) : path
            let parts = normalizedPath.split(separator: "/", omittingEmptySubsequences: false)
            guard parts.count >= 2, parts[0] == "linux-7.0", parts[1] == "sound" else { continue }
            guard kind == "-" || kind == "d",
                !path.hasPrefix("/"), !path.utf8.contains(0),
                !parts.contains(".."), !parts.contains("."),
                !parts.contains(where: \.isEmpty),
                !(kind == "-" && path.hasSuffix("/")),
                path == "linux-7.0/sound" || path.hasPrefix("linux-7.0/sound/")
            else {
                throw HostedAudioModulesFailure.invalid(
                    "Unexpected path or special file in Ubuntu sound source"
                )
            }
            guard seen.insert(path).inserted else {
                throw HostedAudioModulesFailure.invalid(
                    "Duplicate path in Ubuntu sound source: \(path)"
                )
            }
            members.append(HostedAudioTarMember(kind: kind, path: path))
        }
        guard !members.isEmpty else {
            throw HostedAudioModulesFailure.invalid("Ubuntu archive contains no sound source")
        }
        return members
    }

    static func archiveBaseURLs(for pin: HostedAudioModulePin) -> [String] {
        [
            "https://archive.ubuntu.com/ubuntu/pool/main/l/\(pin.source)/",
            "https://launchpad.net/ubuntu/+archive/primary/+sourcefiles/\(pin.source)/\(pin.version)/",
        ]
    }

    static func downloadDisposition(
        commandSucceeded: Bool,
        timedOut: Bool,
        locationIndex: Int,
        locationCount: Int
    ) -> HostedAudioDownloadDisposition {
        guard commandSucceeded, !timedOut else {
            return locationIndex + 1 < locationCount ? .tryNextLocation : .unavailable
        }
        return .verify
    }

    static func validatePackagedSoundcore(
        expectedPath: URL,
        resolvedPath: URL,
        fileExists: Bool,
        package: String,
        owner: String,
        installedVersion: String,
        expectedVersion: String,
        vermagic: String,
        release: String
    ) throws {
        guard resolvedPath.resolvingSymlinksInPath() == expectedPath.resolvingSymlinksInPath(),
            fileExists
        else {
            throw HostedAudioModulesFailure.invalid(
                "AWS soundcore must resolve to its distribution module, not an override"
            )
        }
        let fields = vermagic.split(whereSeparator: \.isWhitespace).map(String.init)
        guard owner == "\(package): \(expectedPath.path)",
            installedVersion == expectedVersion,
            fields.first == release, fields.contains("modversions")
        else {
            throw HostedAudioModulesFailure.invalid(
                "AWS soundcore is not owned by the exact matching Ubuntu module package"
            )
        }
    }
}

enum HostedAudioModulesFailure: Error, LocalizedError {
    case invalid(String)
    case missingTool(String)
    case commandFailed(String, String)

    var errorDescription: String? {
        switch self {
        case .invalid(let message): message
        case .missingTool(let name): "required fixture tool is unavailable: \(name)"
        case .commandFailed(let name, let status): "\(name) failed (\(status))"
        }
    }
}

#if os(Linux) || os(macOS)
    private struct HostedAudioModulesRuntime {
        let environment: [String: String]

        func checkHost() throws {
            guard
                HostedAudioModulesContract.permitsHostedPreparation(
                    environment: environment,
                    isLinux: Self.isLinux,
                    effectiveUID: Self.effectiveUID
                )
            else {
                throw HostedAudioModulesFailure.invalid(
                    "Audio module preparation requires the disposable GitHub-hosted Linux runner as its ordinary user"
                )
            }
        }

        func prepare(session: WendyE2ESession) async throws {
            let existing = try await invoke(
                session,
                ["modinfo", "snd-aloop"],
                timeout: 10,
                requireSuccess: false
            )
            if existing.status.isSuccess {
                print("Using the runner's packaged snd-aloop module")
                return
            }

            let releaseResult = try await invoke(session, ["uname", "-r"], timeout: 10)
            let release = releaseResult.stdout.trimmingCharacters(in: .whitespacesAndNewlines)
            guard !release.isEmpty else {
                throw HostedAudioModulesFailure.invalid("Could not read the running kernel release")
            }
            let versionResult = try await invoke(
                session,
                ["dpkg-query", "-W", "-f=${Version}", "linux-headers-\(release)"],
                timeout: 10
            )
            let version = versionResult.stdout
            guard let pin = HostedAudioModulesContract.pins[release], pin.version == version else {
                try await skipAudio(
                    "No audited ALSA module source for \(release) (\(version)); add its exact-source pin to the Swift E2E command"
                )
                return
            }

            let headers = URL(fileURLWithPath: "/lib/modules/\(release)/build", isDirectory: true)
            _ = try HostedAudioModulesContract.validateHeaders(
                headers: headers,
                release: release,
                machine: Self.machine,
                version: version
            )
            try await requireEmptyStack(session, pin: pin)
            if !pin.buildSoundcore {
                try await validatePackagedSoundcore(session, release: release, version: version)
            }

            let runnerTemp = try requireRunnerTemp()
            let output = runnerTemp.appendingPathComponent(
                "wendy-audio-modules-\(UUID().uuidString.lowercased())",
                isDirectory: true
            )
            try FileManager.default.createDirectory(
                at: output,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            print("Exact-source ALSA build evidence: \(output.path)")

            do {
                try await downloadArchives(session, output: output, pin: pin)
            } catch is HostedAudioTransportUnavailable {
                try await skipAudio(
                    "Audited ALSA source download unavailable for \(release); evidence: \(output.path)"
                )
                return
            }

            let sourceArchive = output.appendingPathComponent(pin.archivePins[0].name)
            let source = output.appendingPathComponent("source", isDirectory: true)
            try FileManager.default.createDirectory(
                at: source,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            let listing = try await invoke(
                session,
                [
                    "tar", "--quoting-style=literal", "--numeric-owner", "--full-time",
                    "--no-recursion", "--wildcards", "-tvzf", sourceArchive.path,
                    "linux-7.0/sound/*",
                ],
                timeout: 300
            )
            let members = try HostedAudioModulesContract.validateTarListing(listing.stdout)
            let sound = source.appendingPathComponent("linux-7.0/sound", isDirectory: true)
            let extract = try await invoke(
                session,
                [
                    "tar", "--extract", "--gzip", "--file", sourceArchive.path, "--directory",
                    source.path,
                    "--no-same-owner", "--no-same-permissions", "--wildcards", "--no-recursion",
                    "linux-7.0/sound/*",
                ],
                timeout: 300
            )
            guard extract.status.isSuccess else {
                throw HostedAudioModulesFailure.commandFailed(
                    "tar extract",
                    String(describing: extract.status)
                )
            }
            try validateExtractedSound(sound, members: members)

            let patchArchive = output.appendingPathComponent(pin.archivePins[1].name)
            let decompressed = try await invoke(
                session,
                ["gzip", "-dc", patchArchive.path],
                timeout: 60,
                requireUTF8: true
            )
            guard decompressed.status.isSuccess else {
                throw HostedAudioModulesFailure.commandFailed(
                    "gzip -dc",
                    String(describing: decompressed.status)
                )
            }
            let selectedPatch = try HostedAudioModulesContract.selectedSoundPatch(
                decompressed.stdout,
                pin: pin
            )
            let patchFile = output.appendingPathComponent("sound.patch")
            try writeExclusive(Data(selectedPatch.utf8), to: patchFile)
            let patchResult = try await invoke(
                session,
                [
                    "patch", "--batch", "--forward", "-p1", "-d",
                    sound.deletingLastPathComponent().path, "--input", patchFile.path,
                ],
                timeout: 300
            )
            try requireCommandSuccess(patchResult, command: "patch \(pin.source) sound changes")

            let buildLog = output.appendingPathComponent("build.log")
            let makeArgs = HostedAudioModulesContract.buildArguments(
                headers: headers,
                sound: sound,
                pin: pin
            )
            let buildResult = try await invoke(
                session,
                ["make"] + makeArgs,
                timeout: 300,
                requireSuccess: false
            )
            try writeExclusive(Data((buildResult.stdout + buildResult.stderr).utf8), to: buildLog)
            try requireCommandSuccess(
                buildResult,
                command: "make \(makeArgs.joined(separator: " "))"
            )

            let modules = try compiledModules(under: sound)
            let required = Set(HostedAudioModulesContract.requiredModules(for: pin))
            guard Set(modules.map { $0.deletingPathExtension().lastPathComponent }) == required,
                modules.count == required.count
            else {
                throw HostedAudioModulesFailure.invalid(
                    "Build did not produce exactly the audited ALSA fixture modules"
                )
            }
            for module in modules {
                let magic = try await invoke(
                    session,
                    ["modinfo", "-F", "vermagic", module.path],
                    timeout: 10
                )
                .stdout.split(whereSeparator: \.isWhitespace).map(String.init)
                guard magic.first == release, magic.contains("modversions") else {
                    throw HostedAudioModulesFailure.invalid(
                        "Incorrect kernel ABI for \(module.lastPathComponent): \(magic.joined(separator: " "))"
                    )
                }
            }

            try await requireEmptyStack(session, pin: pin)
            if !pin.buildSoundcore {
                try await validatePackagedSoundcore(session, release: release, version: version)
            }
            let installed = URL(
                fileURLWithPath: "/lib/modules/\(release)/updates/wendy-audio-regression",
                isDirectory: true
            )
            guard !pathExists(installed) else {
                throw HostedAudioModulesFailure.invalid(
                    "Refusing to reuse an existing audio fixture installation"
                )
            }
            try requireCommandSuccess(
                try await invoke(
                    session,
                    ["sudo", "mkdir", "-p", installed.deletingLastPathComponent().path],
                    timeout: 300
                ),
                command: "sudo mkdir updates"
            )
            try requireCommandSuccess(
                try await invoke(session, ["sudo", "mkdir", installed.path], timeout: 300),
                command: "sudo mkdir fixture"
            )
            for module in modules {
                try requireCommandSuccess(
                    try await invoke(
                        session,
                        [
                            "sudo", "install", "-m", "644", module.path,
                            installed.appendingPathComponent(module.lastPathComponent).path,
                        ],
                        timeout: 300
                    ),
                    command: "sudo install \(module.lastPathComponent)"
                )
            }
            try requireCommandSuccess(
                try await invoke(session, ["sudo", "depmod", "-a", release], timeout: 300),
                command: "sudo depmod"
            )
            for name in HostedAudioModulesContract.requiredModules(for: pin) {
                let resolved = try await invoke(session, ["modinfo", "-n", name], timeout: 10)
                    .stdout.trimmingCharacters(in: .whitespacesAndNewlines)
                let expected = installed.appendingPathComponent("\(name).ko")
                guard
                    URL(fileURLWithPath: resolved).resolvingSymlinksInPath()
                        == expected.resolvingSymlinksInPath()
                else {
                    throw HostedAudioModulesFailure.invalid(
                        "Module lookup does not select this fixture: \(name): \(resolved)"
                    )
                }
            }
            let fixtureModule = try await invoke(
                session,
                ["modinfo", "snd-aloop"],
                timeout: 10,
                requireSuccess: false
            )
            try requireCommandSuccess(fixtureModule, command: "modinfo snd-aloop")
            print(
                "Exact-source ALSA modules prepared; actual loading and PCM checks are still required"
            )
        }

        private func downloadArchives(
            _ session: WendyE2ESession,
            output: URL,
            pin: HostedAudioModulePin
        ) async throws {
            for archive in pin.archivePins {
                let destination = output.appendingPathComponent(archive.name)
                guard !pathExists(destination) else {
                    throw HostedAudioModulesFailure.invalid(
                        "Refusing to overwrite an existing source download"
                    )
                }
                var downloaded = false
                for (index, base) in HostedAudioModulesContract.archiveBaseURLs(for: pin)
                    .enumerated()
                {
                    let result = try await invoke(
                        session,
                        [
                            "curl", "--fail", "--location", "--proto", "=https", "--proto-redir",
                            "=https", "--connect-timeout", "15", "--max-time", "180", "--output",
                            destination.path, base + archive.name,
                        ],
                        timeout: 185,
                        requireSuccess: false
                    )
                    let disposition = HostedAudioModulesContract.downloadDisposition(
                        commandSucceeded: result.status.isSuccess,
                        timedOut: result.timedOut,
                        locationIndex: index,
                        locationCount: HostedAudioModulesContract.archiveBaseURLs(for: pin).count
                    )
                    if disposition != .verify {
                        try removeIfPresent(destination)
                        if disposition == .tryNextLocation {
                            print(
                                "Live Ubuntu source download unavailable; trying its exact Launchpad publication"
                            )
                            continue
                        }
                        throw HostedAudioTransportUnavailable(
                            "both pinned source locations were unavailable for \(archive.name)"
                        )
                    }
                    try HostedAudioModulesContract.verifyArchive(destination, pin: archive)
                    downloaded = true
                    break
                }
                guard downloaded else {
                    throw HostedAudioTransportUnavailable(
                        "source download failed for \(archive.name)"
                    )
                }
            }
        }

        private func requireEmptyStack(
            _ session: WendyE2ESession,
            pin: HostedAudioModulePin
        ) async throws {
            for name in HostedAudioModulesContract.modules {
                let module = URL(
                    fileURLWithPath: "/sys/module/" + name.replacingOccurrences(of: "-", with: "_")
                )
                if pathExists(module) {
                    throw HostedAudioModulesFailure.invalid(
                        "Refusing to replace loaded module \(name)"
                    )
                }
                if HostedAudioModulesContract.requiredModules(for: pin).contains(name) {
                    let result = try await invoke(
                        session,
                        ["modinfo", name],
                        timeout: 10,
                        requireSuccess: false
                    )
                    if result.status.isSuccess {
                        throw HostedAudioModulesFailure.invalid(
                            "Refusing to shadow existing module \(name)"
                        )
                    }
                }
            }
        }

        private func validatePackagedSoundcore(
            _ session: WendyE2ESession,
            release: String,
            version: String
        ) async throws {
            let expected = URL(
                fileURLWithPath: "/lib/modules/\(release)/kernel/sound/soundcore.ko.zst"
            )
            let resolved = try await invoke(
                session,
                ["modinfo", "-k", release, "-n", "soundcore"],
                timeout: 10
            ).stdout.trimmingCharacters(in: .whitespacesAndNewlines)
            let package = "linux-modules-\(release)"
            let owner = try await invoke(session, ["dpkg-query", "-S", expected.path], timeout: 10)
                .stdout.trimmingCharacters(in: .newlines)
            let installedVersion = try await invoke(
                session,
                ["dpkg-query", "-W", "-f=${Version}", package],
                timeout: 10
            ).stdout
            let magic = try await invoke(
                session,
                ["modinfo", "-F", "vermagic", expected.path],
                timeout: 10
            ).stdout
            try HostedAudioModulesContract.validatePackagedSoundcore(
                expectedPath: expected,
                resolvedPath: URL(fileURLWithPath: resolved),
                fileExists: isRegularFile(expected),
                package: package,
                owner: owner,
                installedVersion: installedVersion,
                expectedVersion: version,
                vermagic: magic,
                release: release
            )
        }

        private func invoke(
            _ session: WendyE2ESession,
            _ command: [String],
            timeout: Int,
            requireSuccess: Bool = true,
            requireUTF8: Bool = true
        ) async throws -> WendyE2EShellResult {
            guard let executable = command.first, let path = Self.executable(named: executable)
            else {
                throw HostedAudioModulesFailure.missingTool(command.first ?? "unknown")
            }
            let result = try await session.run(
                executable: path,
                arguments: Array(command.dropFirst()),
                timeoutSeconds: timeout,
                requireUTF8: requireUTF8,
                recording: .privateCommand
            )
            if requireSuccess {
                try requireCommandSuccess(result, command: command.joined(separator: " "))
            }
            return result
        }

        private func requireCommandSuccess(_ result: WendyE2EShellResult, command: String) throws {
            guard result.status.isSuccess, !result.timedOut else {
                throw HostedAudioModulesFailure.commandFailed(
                    command,
                    String(describing: result.status)
                )
            }
        }

        private func requireRunnerTemp() throws -> URL {
            guard let path = environment["RUNNER_TEMP"], !path.isEmpty else {
                throw HostedAudioModulesFailure.invalid("RUNNER_TEMP is not set")
            }
            let url = URL(fileURLWithPath: path, isDirectory: true).standardizedFileURL
            guard isDirectory(url), url.resolvingSymlinksInPath() == url else {
                throw HostedAudioModulesFailure.invalid(
                    "RUNNER_TEMP must be an existing real directory"
                )
            }
            return url
        }

        private func skipAudio(_ reason: String) async throws {
            guard let envPath = environment["GITHUB_ENV"] else {
                throw HostedAudioModulesFailure.invalid(
                    "GITHUB_ENV is not set; cannot report hosted audio skip"
                )
            }
            let envFile = URL(fileURLWithPath: envPath)
            guard isRegularFile(envFile) else {
                throw HostedAudioModulesFailure.invalid("GITHUB_ENV is not a regular file")
            }
            let handle = try FileHandle(forWritingTo: envFile)
            defer { try? handle.close() }
            try handle.seekToEnd()
            try handle.write(contentsOf: Data("WENDY_HOSTED_AUDIO=unavailable\n".utf8))
            let escaped = reason.replacingOccurrences(of: "%", with: "%25")
                .replacingOccurrences(of: "\r", with: "%0D")
                .replacingOccurrences(of: "\n", with: "%0A")
            print("::warning title=Hosted audio gates skipped::\(escaped)")
        }

        private func compiledModules(under root: URL) throws -> [URL] {
            guard
                let enumerator = FileManager.default.enumerator(
                    at: root,
                    includingPropertiesForKeys: [
                        .isRegularFileKey, .isDirectoryKey, .isSymbolicLinkKey,
                    ]
                )
            else { throw HostedAudioModulesFailure.invalid("Could not inspect built ALSA modules") }
            var modules: [URL] = []
            for case let url as URL in enumerator {
                let values = try url.resourceValues(forKeys: [
                    .isRegularFileKey, .isDirectoryKey, .isSymbolicLinkKey,
                ])
                guard values.isSymbolicLink != true else {
                    throw HostedAudioModulesFailure.invalid(
                        "Unexpected link in extracted/build source: \(url.path)"
                    )
                }
                if url.pathExtension == "ko" {
                    guard values.isRegularFile == true else {
                        throw HostedAudioModulesFailure.invalid(
                            "Unexpected non-file module: \(url.path)"
                        )
                    }
                    modules.append(url)
                }
            }
            return modules
        }

        private func validateExtractedSound(_ sound: URL, members: [HostedAudioTarMember]) throws {
            guard isDirectory(sound) else {
                throw HostedAudioModulesFailure.invalid(
                    "Ubuntu archive contains no extracted sound source"
                )
            }
            for member in members {
                let relative =
                    member.path == "linux-7.0/sound"
                    ? "" : String(member.path.dropFirst("linux-7.0/sound/".count))
                let url = relative.isEmpty ? sound : sound.appendingPathComponent(relative)
                let values = try url.resourceValues(forKeys: [
                    .isRegularFileKey, .isDirectoryKey, .isSymbolicLinkKey,
                ])
                guard values.isSymbolicLink != true,
                    member.kind == "d" ? values.isDirectory == true : values.isRegularFile == true
                else {
                    throw HostedAudioModulesFailure.invalid(
                        "Unexpected extracted tar member: \(member.path)"
                    )
                }
            }
        }

        private func writeExclusive(_ data: Data, to url: URL) throws {
            guard !pathExists(url) else {
                throw HostedAudioModulesFailure.invalid(
                    "Refusing to overwrite \(url.lastPathComponent)"
                )
            }
            guard
                FileManager.default.createFile(
                    atPath: url.path,
                    contents: data,
                    attributes: [.posixPermissions: 0o600]
                )
            else {
                throw HostedAudioModulesFailure.invalid("Could not create \(url.lastPathComponent)")
            }
        }

        private func removeIfPresent(_ url: URL) throws {
            if pathExists(url) { try FileManager.default.removeItem(at: url) }
        }

        private func pathExists(_ url: URL) -> Bool {
            var info = stat()
            return lstat(url.path, &info) == 0
        }

        private func isDirectory(_ url: URL) -> Bool {
            var info = stat()
            return lstat(url.path, &info) == 0 && (info.st_mode & S_IFMT) == S_IFDIR
        }

        private func isRegularFile(_ url: URL) -> Bool {
            var info = stat()
            return lstat(url.path, &info) == 0 && (info.st_mode & S_IFMT) == S_IFREG
        }

        private static var isLinux: Bool {
            #if os(Linux)
                true
            #else
                false
            #endif
        }

        private static var effectiveUID: UInt32 {
            #if os(Linux)
                Glibc.geteuid()
            #elseif os(macOS)
                Darwin.geteuid()
            #else
                .max
            #endif
        }

        private static var machine: String {
            #if arch(x86_64)
                "x86_64"
            #elseif arch(arm64)
                "aarch64"
            #else
                "unsupported"
            #endif
        }

        private static func executable(named name: String) -> String? {
            if name.hasPrefix("/") {
                return FileManager.default.isExecutableFile(atPath: name) ? name : nil
            }
            for directory in (ProcessInfo.processInfo.environment["PATH"] ?? "").split(
                separator: ":"
            ) {
                let candidate = URL(fileURLWithPath: String(directory), isDirectory: true)
                    .appendingPathComponent(name)
                if FileManager.default.isExecutableFile(atPath: candidate.path) {
                    return candidate.path
                }
            }
            return nil
        }
    }
#endif

private struct HostedAudioTransportUnavailable: Error, CustomStringConvertible {
    let description: String
    init(_ description: String) { self.description = description }
}
