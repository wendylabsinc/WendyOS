import ArgumentParser
import CoreFoundation
import Foundation

#if os(Linux)
    import Glibc
#elseif os(macOS)
    import Darwin
#endif

struct Go2CameraPlanCommand: ParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "go2-camera-plan",
        abstract: "Generate a physical Go2 camera plan without contacting devices.",
        shouldDisplay: false
    )

    @Option(name: .long, help: "WendyOS repository root.")
    var repository = "."

    @Option(name: .long, help: "Inventory JSON containing reviewed, saved observations.")
    var inventory: String

    @Option(name: .long, help: "New private output directory for the plan.")
    var output: String

    func run() throws {
        let plan = try Go2CameraRehearsalPlan.generate(
            inventory: URL(fileURLWithPath: inventory),
            output: URL(fileURLWithPath: output, isDirectory: true),
            repository: URL(fileURLWithPath: repository, isDirectory: true)
        )
        print(
            "Generated physical plan with all cases not_run; device acceptance remains not_run: "
                + ((plan["output"] as? String) ?? output)
        )
    }
}

struct Go2CameraRehearsalPlan {
    static let sourcePaths = [
        ".github/regression-coverage/manual/go2-record-cdr.py",
        "go/internal/agent/ros2camera/frame.go",
        "go/internal/agent/ros2camera/writer_linux.go",
        "go/internal/agent/services/video_service.go",
        "go/internal/shared/appconfig/annotation.go",
        "swift/WendyE2ETests/Sources/SwiftE2ETestingCLI/Go2CameraRehearsalPlan.swift",
        ".github/regression-coverage/manual/go2-camera-rehearsal.txt",
        ".github/regression-coverage/manual/go2-container-consumer.py",
    ]

    static let recordNames = [
        "device_info", "installed_agent", "camera_list", "kernel_module",
        "ros_interfaces", "baseline_apps", "recovery",
    ]

    static func generate(inventory: URL, output: URL, repository: URL) throws -> [String: Any] {
        let root = repository.standardizedFileURL.resolvingSymlinksInPath()
        let inventoryObject = try jsonObject(at: inventory)
        let cli = try artifact(inventoryObject["cli_binary"])
        let agent = try artifact(inventoryObject["agent_binary"])
        guard let cliPath = cli["path"] as? String,
            FileManager.default.isExecutableFile(atPath: cliPath)
        else { throw invalid("CLI must be executable") }

        guard var target = inventoryObject["target"] as? [String: Any],
            let robot = inventoryObject["robot"] as? [String: Any],
            let recordPaths = inventoryObject["records"] as? [String: Any]
        else { throw invalid("inventory must contain target, robot and records objects") }

        for key in ["selector", "serial", "owner", "board", "kernel", "camera_stable_id"] {
            _ = try line(target[key], message: "need nonempty single-line identity: target.\(key)")
        }
        for key in ["serial", "model", "firmware", "firmware_record", "wired_interface"] {
            _ = try line(robot[key], message: "need nonempty single-line identity: robot.\(key)")
        }
        let selector = try line(target["selector"], message: "need exact selector")
        let stableID = try line(
            target["camera_stable_id"],
            message: "need observed camera identity"
        )
        guard !selector.hasPrefix("-"), stableID.hasPrefix("ros2:") else {
            throw invalid("need exact selector and observed ROS camera identity")
        }

        guard try line(robot["model"], message: "need robot model") == "Unitree Go2",
            robot["topic"] as? String == "/frontvideostream",
            integer(robot["resolution"]) == 360
        else { throw invalid("plan targets the original Go2 front360p firmware case") }

        guard let sourceCommit = inventoryObject["source_commit"] as? String,
            matches(sourceCommit, pattern: "^[0-9a-f]{40}$")
        else { throw invalid("pin full source commit") }
        guard let consumerImage = inventoryObject["consumer_image"] as? String,
            matches(consumerImage, pattern: "^[^\\s]+@sha256:[0-9a-f]{64}$")
        else { throw invalid("pin the reviewed GStreamer consumer image digest") }

        var records: [String: Any] = [:]
        for name in recordNames {
            records[name] = try artifact(recordPaths[name])
        }
        let firmwareRecordPath = try line(
            robot["firmware_record"],
            message: "need nonempty single-line identity: robot.firmware_record"
        )
        let firmwareRecord = try artifact(firmwareRecordPath)
        let cameraListPath = try requiredString(
            (records["camera_list"] as? [String: Any])?["path"],
            "missing camera-list record"
        )
        let cameraRows =
            try JSONSerialization.jsonObject(
                with: Data(contentsOf: URL(fileURLWithPath: cameraListPath))
            ) as? [[String: Any]] ?? []
        let matches = cameraRows.filter { $0["stable_id"] as? String == stableID }
        guard matches.count == 1, let cameraID = integer(matches.first?["id"]),
            (128...199).contains(cameraID)
        else { throw invalid("exact ROS camera must appear once in observed list") }
        target["node"] = "/dev/video\(cameraID)"
        guard let node = target["node"] as? String else {
            throw invalid("could not derive an exact camera node")
        }

        let resolvedOutput = output.standardizedFileURL.resolvingSymlinksInPath()
        try FileManager.default.createDirectory(
            at: resolvedOutput.deletingLastPathComponent(),
            withIntermediateDirectories: true
        )
        try Go2RecordingArchiveContract.createNewOutputDirectory(resolvedOutput)

        let nonce =
            "go2-camera-"
            + UUID().uuidString.replacingOccurrences(of: "-", with: "")
            .lowercased().prefix(12)
        let nonceString = String(nonce)
        let base = [cliPath, "--device", selector]
        let planSourceHashes = try sourceDigests(repository: root)
        let cases = Dictionary(
            uniqueKeysWithValues: [
                "physical_identity", "raw_cdr_recording", "native_cli_decode",
                "camera_container_delivery", "recorded_service_replay", "cleanup",
            ].map { ($0, "not_run") }
        )
        var plan: [String: Any] = [
            "schema_version": 1,
            "nonce": nonceString,
            "target": target,
            "robot": robot,
            "source_commit": sourceCommit,
            "cli": cli,
            "agent": agent,
            "firmware_record": firmwareRecord,
            "records": records,
            "consumer_image": consumerImage,
            "source_sha256": planSourceHashes,
            "cases": cases,
        ]

        let captureArguments =
            base + [
                "device", "camera", "view", "--stable-id", stableID,
                "--stdout", "--non-interactive",
            ]
        let guardian = root.appendingPathComponent(".github/scripts/run-owned-media-test.py")
        let capture = """
            #!/bin/sh
            set -eu
            umask 077
            cd \(shellQuote(resolvedOutput.path))
            set -C
            \(shellJoin(["python3", guardian.path, "--timeout", "35", "--"] + captureArguments)) > physical.h264 2> physical.stderr
            """
        try writeText(capture + "\n", to: resolvedOutput.appendingPathComponent("capture-cli.sh"))

        let recorder = root.appendingPathComponent(
            ".github/regression-coverage/manual/go2-record-cdr.py"
        )
        try FileManager.default.copyItem(
            at: recorder,
            to: resolvedOutput.appendingPathComponent("go2-record-cdr.py")
        )
        let replayProcedure = root.appendingPathComponent(
            ".github/regression-coverage/manual/go2-recorded-replay.txt"
        )
        try FileManager.default.copyItem(
            at: replayProcedure,
            to: resolvedOutput.appendingPathComponent("go2-recorded-replay.txt")
        )

        let app = resolvedOutput.appendingPathComponent("consumer", isDirectory: true)
        try FileManager.default.createDirectory(
            at: app,
            withIntermediateDirectories: false,
            attributes: [.posixPermissions: 0o700]
        )
        let appID = "sh.wendy.tests." + nonceString.replacingOccurrences(of: "-", with: "_")
        let appManifest: [String: Any] = [
            "appId": appID,
            "version": "1",
            "entitlements": [["type": "camera"]],
            "env": ["GO2_CAMERA_NODE": node, "GO2_CAMERA_NONCE": nonceString],
        ]
        try writeJSON(appManifest, to: app.appendingPathComponent("wendy.json"))
        try writeText(
            "FROM \(consumerImage)\nCOPY go2-container-consumer.py /go2-container-consumer.py\nENTRYPOINT [\"python3\", \"/go2-container-consumer.py\"]\n",
            to: app.appendingPathComponent("Dockerfile")
        )
        let consumer = root.appendingPathComponent(
            ".github/regression-coverage/manual/go2-container-consumer.py"
        )
        try FileManager.default.copyItem(
            at: consumer,
            to: app.appendingPathComponent("go2-container-consumer.py")
        )
        plan["consumer_app_id"] = appID
        plan["generated_sha256"] = try artifacts(in: app)
        try writeJSON(plan, to: resolvedOutput.appendingPathComponent("plan.json"))

        let commands: [String: [String]] = [
            "device_info": base + ["--json", "device", "info"],
            "cameras": base + ["--json", "device", "camera", "list"],
            "apps_before_and_after": base + ["--json", "device", "apps", "list"],
            "deploy_owned_consumer": base + [
                "--json", "run", "--prefix", app.path, "--detach", "--yes", "--no-restart",
            ],
            "owned_consumer_logs": base + [
                "--json", "device", "logs", "--app", appID, "--tail", "100", "--no-follow",
            ],
            "remove_owned_consumer": base + ["device", "apps", "remove", appID, "--force"],
        ]
        try writeJSON(commands, to: resolvedOutput.appendingPathComponent("commands.json"))

        let template = root.appendingPathComponent(
            ".github/regression-coverage/manual/go2-camera-rehearsal.txt"
        )
        var guide = try String(contentsOf: template, encoding: .utf8)
        guide = guide.replacingOccurrences(of: "@PLAN@", with: shellQuote(resolvedOutput.path))
            .replacingOccurrences(of: "@NODE@", with: node)
            .replacingOccurrences(of: "@NONCE@", with: nonceString)
        let changing = Set(["deploy_owned_consumer", "remove_owned_consumer"])
        let commandOrder = [
            "device_info", "cameras", "apps_before_and_after", "deploy_owned_consumer",
            "owned_consumer_logs", "remove_owned_consumer",
        ]
        let sections = [
            commandOrder.filter { !changing.contains($0) },
            ["deploy_owned_consumer", "remove_owned_consumer"],
        ]
        for names in sections {
            let section =
                names.contains("deploy_owned_consumer")
                ? "\nExact commands that change the target (run only at steps5 and7, for this generated app ID):\n"
                : "\nExact read-only commands:\n"
            guide += section
            for name in names {
                guard let arguments = commands[name] else {
                    throw invalid("missing generated command: \(name)")
                }
                guide += "\(name): \(shellJoin(arguments))\n"
            }
        }
        try writeText(guide, to: resolvedOutput.appendingPathComponent("procedure.txt"))

        var generated = try artifacts(in: app)
        for name in [
            "capture-cli.sh", "go2-record-cdr.py", "go2-recorded-replay.txt", "commands.json",
            "procedure.txt",
        ] {
            generated[name] =
                try artifact(
                    resolvedOutput.appendingPathComponent(name).path
                )["sha256"] as? String
        }
        plan["generated_sha256"] = generated
        try writeJSON(plan, to: resolvedOutput.appendingPathComponent("plan.json"))
        plan["output"] = resolvedOutput.path
        return plan
    }

    private static func sourceDigests(repository: URL) throws -> [String: String] {
        try Dictionary(
            uniqueKeysWithValues: sourcePaths.map { path in
                let descriptor = try artifact(repository.appendingPathComponent(path).path)
                guard let digest = descriptor["sha256"] as? String else {
                    throw invalid("could not hash source: \(path)")
                }
                return (path, digest)
            }
        )
    }

    private static func artifacts(in directory: URL) throws -> [String: String] {
        let files = try FileManager.default.contentsOfDirectory(
            at: directory,
            includingPropertiesForKeys: nil
        )
        .sorted { $0.lastPathComponent < $1.lastPathComponent }
        return try Dictionary(
            uniqueKeysWithValues: files.map { file in
                let descriptor = try artifact(file.path)
                guard let digest = descriptor["sha256"] as? String else {
                    throw invalid("could not hash generated file: \(file.lastPathComponent)")
                }
                return (file.lastPathComponent, digest)
            }
        )
    }

    private static func artifact(_ value: Any?) throws -> [String: Any] {
        let path = try line(value, message: "need nonempty artifact path")
        let url = URL(fileURLWithPath: path).standardizedFileURL.resolvingSymlinksInPath()
        var info = stat()
        guard lstat(url.path, &info) == 0, (info.st_mode & S_IFMT) == S_IFREG,
            info.st_size > 0
        else { throw invalid("need nonempty provenance file: \(url.path)") }
        let bytes = try Data(contentsOf: url, options: [.mappedIfSafe])
        return ["path": url.path, "sha256": try Go2RecordingArchiveContract.sha256(bytes)]
    }

    private static func jsonObject(at url: URL) throws -> [String: Any] {
        guard
            let object = try JSONSerialization.jsonObject(
                with: Data(contentsOf: url),
                options: [.fragmentsAllowed]
            ) as? [String: Any]
        else { throw invalid("inventory must be a JSON object") }
        return object
    }

    private static func line(_ value: Any?, message: String) throws -> String {
        guard let text = value as? String,
            !text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty,
            !text.unicodeScalars.contains(where: { $0.value < 32 })
        else { throw invalid(message) }
        return text
    }

    private static func requiredString(_ value: Any?, _ message: String) throws -> String {
        try line(value, message: message)
    }

    private static func integer(_ value: Any?) -> Int? {
        guard let number = value as? NSNumber, CFGetTypeID(number) != CFBooleanGetTypeID() else {
            return nil
        }
        return Int(number.stringValue)
    }

    private static func matches(_ value: String, pattern: String) -> Bool {
        value.range(of: pattern, options: .regularExpression) != nil
    }

    private static func writeJSON(_ value: Any, to url: URL) throws {
        var data = try JSONSerialization.data(
            withJSONObject: value,
            options: [.prettyPrinted, .sortedKeys]
        )
        data.append(0x0a)
        try data.write(to: url, options: .atomic)
    }

    private static func writeText(_ value: String, to url: URL) throws {
        try Data(value.utf8).write(to: url, options: .atomic)
    }

    private static func shellJoin(_ arguments: [String]) -> String {
        arguments.map(shellQuote).joined(separator: " ")
    }

    private static func shellQuote(_ value: String) -> String {
        let safe = CharacterSet(
            charactersIn: "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_@%+=:,./-"
        )
        if !value.isEmpty && value.unicodeScalars.allSatisfy({ safe.contains($0) }) {
            return value
        }
        return "'" + value.replacingOccurrences(of: "'", with: "'\\''") + "'"
    }

    private static func invalid(_ message: String) -> Go2RecordingArchiveContract.Failure {
        .invalid(message)
    }
}
