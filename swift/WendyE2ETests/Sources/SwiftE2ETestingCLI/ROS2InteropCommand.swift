import ArgumentParser
import Dispatch
import Foundation
import WendyE2ETesting

#if os(Linux)
    import Glibc
#endif

struct ROS2InteropCommand: AsyncParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "ros2-interop",
        abstract: "Run the ROS 2 interoperability integration cases.",
        shouldDisplay: false
    )

    @Option(name: .long, help: "WendyOS repository root.")
    var repository: String = "."

    @Option(name: .long, help: "Run only this Go test pattern.")
    var pattern: String?

    @Option(
        name: .long,
        help: "Run one networking scope: loopback-only, wider-discovery or isolated-app."
    )
    var scope: ROS2InteropScope?

    mutating func run() async throws {
        #if os(Linux)
            let runner = try await ROS2InteropRunner(
                repository: URL(fileURLWithPath: repository, isDirectory: true)
            )
            let cancellation = ROS2InteropSignalCancellation()
            let selectedPattern = pattern
            let selectedScope = scope
            defer { cancellation.restore() }
            let operation = Task {
                try await runner.run(pattern: selectedPattern, scope: selectedScope)
            }
            cancellation.install(operation)
            try await operation.value
        #else
            throw ValidationError("ROS 2 interoperability runs require Linux.")
        #endif
    }
}

enum ROS2InteropScope: String, ExpressibleByArgument, CaseIterable {
    case loopbackOnly = "loopback-only"
    case widerDiscovery = "wider-discovery"
    case isolatedApp = "isolated-app"

    var goTestPattern: String {
        switch self {
        case .loopbackOnly, .widerDiscovery:
            "^TestROS2Node"
        case .isolatedApp:
            "^TestIsolatedROS2App"
        }
    }

    var requiredTests: [String] {
        switch self {
        case .loopbackOnly, .widerDiscovery:
            [
                "TestROS2NodesReceiveTemperatureSamples",
                "TestROS2NodesReceiveRawByteSamples",
                "TestROS2NodeReceivesAPairedTemperatureSensor",
            ]
        case .isolatedApp:
            ["TestIsolatedROS2AppReceivesAPairedTemperatureSensor"]
        }
    }

    var dockerArguments: [String] {
        switch self {
        case .loopbackOnly:
            ["--network", "none"]
        case .widerDiscovery:
            []
        case .isolatedApp:
            ["--network", "none", "--cap-add", "SYS_ADMIN", "--cap-add", "NET_ADMIN"]
        }
    }

    var testEnvironment: [String: String] {
        switch self {
        case .loopbackOnly:
            [:]
        case .widerDiscovery:
            [
                "WENDY_ROS2_INTEROP_LOCALHOST_ONLY": "0",
                "CYCLONEDDS_URI": Self.cycloneConfiguration,
            ]
        case .isolatedApp:
            ["WENDY_ROS2_INTEROP_NETNS": "1"]
        }
    }

    static let cycloneConfiguration =
        "<CycloneDDS><Domain><General><Interfaces><NetworkInterface name=\"lo\" multicast=\"true\"/><NetworkInterface autodetermine=\"true\"/></Interfaces></General><Discovery><ParticipantIndex>auto</ParticipantIndex><Peers><Peer address=\"127.0.0.1\"/></Peers></Discovery><SharedMemory><Enable>false</Enable></SharedMemory></Domain></CycloneDDS>"

    static func selection(scope: Self?, pattern: String?) -> [Self] {
        if let scope { return [scope] }
        return pattern == nil ? allCases : [.loopbackOnly]
    }
}

enum ROS2InteropCommandEnvironment {
    static func goCrossCompile(
        host: [String: String],
        architecture: String
    ) -> [String: String] {
        var environment = host
        environment["CGO_ENABLED"] = "0"
        environment["GOOS"] = "linux"
        environment["GOARCH"] = architecture
        return environment
    }
}

struct ROS2InteropTestResult {
    let succeeds: Bool
    let exitCode: Int?
    let timedOut: Bool
    let output: String

    func requirePasses(_ names: [String], scope: ROS2InteropScope) throws {
        guard succeeds, !timedOut else {
            throw ValidationError(
                "\(scope.rawValue) failed with exit \(String(describing: exitCode))"
            )
        }
        let lines = output.split(separator: "\n")
        guard !lines.contains(where: { $0.hasPrefix("--- SKIP:") }) else {
            throw ValidationError("\(scope.rawValue) skipped a ROS 2 interoperability case")
        }
        guard !lines.contains(where: { $0.hasPrefix("--- FAIL:") }) else {
            throw ValidationError(
                "\(scope.rawValue) reported a failing ROS 2 interoperability case"
            )
        }
        guard lines.contains(where: { $0.hasPrefix("--- PASS: Test") }) else {
            throw ValidationError("\(scope.rawValue) ran no ROS 2 interoperability tests")
        }
        for name in names {
            let prefix = "--- PASS: \(name) "
            guard lines.contains(where: { $0.hasPrefix(prefix) }) else {
                throw ValidationError("\(scope.rawValue) did not pass \(name)")
            }
        }
    }

    func requireSwiftOwnedObservations(scope: ROS2InteropScope) throws {
        try ROS2InteropObservationContract.validate(output, scope: scope)
    }
}

struct ROS2InteropObservation: Decodable {
    let schemaVersion: Int
    let observedAtUnixNanos: Int64
    let scenario: String
    let rmw: String
    let isolated: Bool?
    let expectedSamples: Int?
    let topic: String?
    let reliability: String?
    let order: String?
    let frameID: String?
    let floor: Double?
    let subscriberSucceeded: Bool
    let subscriberError: String?
    let supervisorConnected: Bool?
    let records: [Record]

    enum CodingKeys: String, CodingKey {
        case schemaVersion = "schema_version"
        case observedAtUnixNanos = "observed_at_unix_nanos"
        case scenario
        case rmw
        case isolated
        case expectedSamples = "expected_samples"
        case topic
        case reliability
        case order
        case frameID = "frame_id"
        case floor
        case subscriberSucceeded = "subscriber_succeeded"
        case subscriberError = "subscriber_error"
        case supervisorConnected = "supervisor_connected"
        case records
    }

    struct Record: Decodable {
        let ready: Bool?
        let temperature: Double?
        let variance: Double?
        let frameID: String?
        let sec: Int64?
        let nanosec: Int64?
        let data: [Int]?
        let dataOffset: Int?
        let dim: [JSONValue]?
        let timing: Timing?
        let graph: Graph?

        enum CodingKeys: String, CodingKey {
            case ready
            case temperature
            case variance
            case frameID = "frame_id"
            case sec
            case nanosec
            case data
            case dataOffset = "data_offset"
            case dim
            case timing
            case graph
        }
    }

    struct Timing: Decodable {
        let frameID: String
        let sec: Int64
        let nanosec: Int64
        let statuses: Int
        let level: Int
        let name: String
        let message: String
        let hardwareID: String
        let values: [String: String]

        enum CodingKeys: String, CodingKey {
            case frameID = "frame_id"
            case sec
            case nanosec
            case statuses
            case level
            case name
            case message
            case hardwareID = "hardware_id"
            case values
        }
    }

    struct Graph: Decodable {
        let types: [String]
        let publishers: Int
        let timingTypes: [String]?
        let timingPublishers: Int?

        enum CodingKeys: String, CodingKey {
            case types
            case publishers
            case timingTypes = "timing_types"
            case timingPublishers = "timing_publishers"
        }
    }

    enum JSONValue: Decodable {
        case array([JSONValue])
        case object([String: JSONValue])
        case string(String)
        case integer(Int64)
        case decimal(Double)
        case boolean(Bool)
        case null

        init(from decoder: any Decoder) throws {
            let value = try decoder.singleValueContainer()
            if value.decodeNil() {
                self = .null
            } else if let boolean = try? value.decode(Bool.self) {
                self = .boolean(boolean)
            } else if let integer = try? value.decode(Int64.self) {
                self = .integer(integer)
            } else if let decimal = try? value.decode(Double.self) {
                self = .decimal(decimal)
            } else if let string = try? value.decode(String.self) {
                self = .string(string)
            } else if let array = try? value.decode([JSONValue].self) {
                self = .array(array)
            } else if let object = try? value.decode([String: JSONValue].self) {
                self = .object(object)
            } else {
                throw DecodingError.dataCorruptedError(
                    in: value,
                    debugDescription: "unsupported JSON value in ROS 2 observation"
                )
            }
        }
    }
}

enum ROS2InteropObservationContract {
    static let marker = "WENDY_E2E_OBSERVATION:"
    private static let rmws = ["rmw_cyclonedds_cpp", "rmw_fastrtps_cpp"]

    private struct Stamp: Hashable {
        let seconds: Int64
        let nanoseconds: Int64

        var epochNanoseconds: Int64? {
            let (wholeSeconds, multiplyOverflow) = seconds.multipliedReportingOverflow(
                by: 1_000_000_000
            )
            guard !multiplyOverflow else { return nil }
            let (value, addOverflow) = wholeSeconds.addingReportingOverflow(nanoseconds)
            return addOverflow ? nil : value
        }
    }

    static func validate(_ output: String, scope: ROS2InteropScope) throws {
        let observations = try output.split(separator: "\n").compactMap {
            line -> ROS2InteropObservation? in
            guard let marker = line.range(of: marker) else { return nil }
            let json = String(line[marker.upperBound...])
            return try JSONDecoder().decode(ROS2InteropObservation.self, from: Data(json.utf8))
        }
        guard
            observations.allSatisfy({
                ["temperature", "raw-bytes", "paired-temperature"].contains($0.scenario)
            })
        else {
            throw ValidationError("\(scope.rawValue) reported an unknown ROS 2 observation")
        }
        let temperatures = observations.filter { $0.scenario == "temperature" }
        let rawBytes = observations.filter { $0.scenario == "raw-bytes" }
        let pairedTemperatures = observations.filter { $0.scenario == "paired-temperature" }
        let expectedPairedRMWS = Set(rmws)
        guard pairedTemperatures.count == expectedPairedRMWS.count,
            Set(pairedTemperatures.map(\.rmw)) == expectedPairedRMWS
        else {
            throw ValidationError("\(scope.rawValue) did not report both paired SensorLink cases")
        }
        for observation in pairedTemperatures {
            try validatePairedTemperature(
                observation,
                scope: scope,
                expectsIsolatedApp: scope == .isolatedApp
            )
        }

        if scope == .isolatedApp {
            guard temperatures.isEmpty, rawBytes.isEmpty else {
                throw ValidationError("isolated-app scope reported unrelated ROS 2 cases")
            }
            return
        }
        let expectedTemperatureKeys = Set(
            rmws.flatMap { rmw in
                ["reliable", "best_effort"].flatMap { reliability in
                    ["subscriber_first", "writer_far_ahead"].map { order in
                        "\(rmw)|\(reliability)|\(order)"
                    }
                }
            }
        )
        let actualTemperatureKeys = Set(
            temperatures.map {
                "\($0.rmw)|\($0.reliability ?? "")|\($0.order ?? "")"
            }
        )
        guard actualTemperatureKeys == expectedTemperatureKeys,
            temperatures.count == expectedTemperatureKeys.count
        else {
            throw ValidationError("\(scope.rawValue) did not report all temperature cases")
        }
        for observation in temperatures {
            try validateTemperature(observation, scope: scope)
        }

        guard rawBytes.count == rmws.count,
            Set(rawBytes.map(\.rmw)) == Set(rmws)
        else {
            throw ValidationError("\(scope.rawValue) did not report both raw-byte cases")
        }
        for observation in rawBytes {
            try validateRawBytes(observation, scope: scope)
        }
    }

    private static func validatePairedTemperature(
        _ observation: ROS2InteropObservation,
        scope: ROS2InteropScope,
        expectsIsolatedApp: Bool
    ) throws {
        let topic = "/sensorlink/porch_board/chip_temperature"
        let frameID = "sensorlink/porch_board"
        let expectedReadings: Set<Double> = [20.5, 21, 21.5]
        guard observation.schemaVersion == 1,
            observation.isolated == expectsIsolatedApp,
            observation.expectedSamples == 12,
            observation.topic == topic,
            observation.supervisorConnected == true,
            observation.subscriberSucceeded,
            observation.subscriberError == nil
        else {
            throw ValidationError("\(scope.rawValue) paired SensorLink observation is incomplete")
        }

        let messages = observation.records.filter { $0.temperature != nil }
        guard messages.count >= 12 else {
            throw ValidationError("\(scope.rawValue) received fewer than 12 SensorLink readings")
        }
        var readings = Set<Double>()
        var stamps: [Stamp] = []
        for message in messages {
            guard let value = message.temperature,
                expectedReadings.contains(value),
                message.frameID == frameID,
                let seconds = message.sec,
                let nanoseconds = message.nanosec
            else {
                throw ValidationError(
                    "\(scope.rawValue) SensorLink reading differs from its contract"
                )
            }
            readings.insert(value)
            stamps.append(Stamp(seconds: seconds, nanoseconds: nanoseconds))
        }
        guard readings == expectedReadings else {
            throw ValidationError("\(scope.rawValue) SensorLink did not deliver all three readings")
        }

        var spaced = 0
        for index in 1..<stamps.count {
            guard let previous = stamps[index - 1].epochNanoseconds,
                let current = stamps[index].epochNanoseconds
            else {
                throw ValidationError("\(scope.rawValue) SensorLink timestamp overflowed")
            }
            let (gap, overflow) = current.subtractingReportingOverflow(previous)
            guard !overflow, gap > 0, gap <= 200_000_000 else {
                throw ValidationError("\(scope.rawValue) SensorLink timestamp gap is invalid")
            }
            let offset = gap - 20_000_000
            if offset > -1_000 && offset < 1_000 {
                spaced += 1
            }
        }
        let spacedRequired = (stamps.count - 1) * 2 / 3
        guard spaced >= spacedRequired,
            let lastStamp = stamps.last?.epochNanoseconds
        else {
            throw ValidationError("\(scope.rawValue) SensorLink timestamps are not spaced at 20ms")
        }
        let nowNanoseconds = observation.observedAtUnixNanos
        let (age, ageOverflow) = nowNanoseconds.subtractingReportingOverflow(lastStamp)
        guard !ageOverflow, age >= -1_000_000_000, age <= 30_000_000_000 else {
            throw ValidationError(
                "\(scope.rawValue) last SensorLink reading is outside its time window"
            )
        }

        let timings = observation.records.compactMap(\.timing)
        guard timings.count >= 12 else {
            throw ValidationError(
                "\(scope.rawValue) received fewer than 12 SensorLink timing records"
            )
        }
        let readingStamps = Set(stamps)
        var matched = 0
        for timing in timings {
            guard timing.statuses == 1,
                timing.frameID == frameID,
                timing.name == topic,
                timing.hardwareID == "asset:7"
            else {
                throw ValidationError("\(scope.rawValue) SensorLink timing identity is incorrect")
            }
            let fixedValues = [
                "readings": "1",
                "sample_period_nanos": "20000000",
                "native_clock_domain": "SENSORLINK_SOURCE",
                "native_uncertainty_nanos": "150000",
                "mapping_segment": "sensorlink-source-1",
                "confidence": "source_reported",
            ]
            guard fixedValues.allSatisfy({ timing.values[$0.key] == $0.value }) else {
                throw ValidationError("\(scope.rawValue) SensorLink timing metadata is incorrect")
            }
            let sequence = UInt32(timing.values["sequence"] ?? "") ?? 0
            let nativeTimestamp = (5_000_000 + UInt64(sequence) * 20_000) * 1_000
            guard timing.values["native_timestamp_nanos"] == String(nativeTimestamp),
                let mappingText = timing.values["mapping_uncertainty_nanos"],
                let mapping = UInt64(mappingText),
                mapping <= UInt64(Int64.max),
                timing.values["timestamp_uncertainty_nanos"] == String(150_000 + mapping),
                timing.level == 0,
                !timing.message.isEmpty
            else {
                throw ValidationError("\(scope.rawValue) SensorLink timing bounds are incorrect")
            }
            if readingStamps.contains(Stamp(seconds: timing.sec, nanoseconds: timing.nanosec)) {
                matched += 1
            }
        }
        guard matched >= 6 else {
            throw ValidationError("\(scope.rawValue) fewer than six timing records match readings")
        }

        let graphs = observation.records.compactMap(\.graph)
        guard let graph = graphs.last,
            graph.publishers >= 1,
            graph.types == ["sensor_msgs/msg/Temperature"],
            let timingPublishers = graph.timingPublishers,
            timingPublishers >= 1,
            graph.timingTypes == ["diagnostic_msgs/msg/DiagnosticArray"]
        else {
            throw ValidationError("\(scope.rawValue) ROS graph is missing SensorLink publishers")
        }
    }

    private static func validateTemperature(
        _ observation: ROS2InteropObservation,
        scope: ROS2InteropScope
    ) throws {
        guard observation.schemaVersion == 1,
            let frameID = observation.frameID,
            let floor = observation.floor,
            observation.subscriberSucceeded,
            observation.subscriberError == nil
        else {
            throw ValidationError("\(scope.rawValue) temperature observation is incomplete")
        }
        let expectedFloor = observation.order == "writer_far_ahead" ? 400.0 : 0.0
        guard floor == expectedFloor else {
            throw ValidationError(
                "\(scope.rawValue) temperature publisher started at the wrong sample"
            )
        }
        let graph = observation.records.compactMap(\.graph)
        guard let graph = graph.last,
            graph.publishers >= 1,
            graph.types == ["sensor_msgs/msg/Temperature"]
        else {
            throw ValidationError("\(scope.rawValue) ROS graph has the wrong Temperature writer")
        }
        let messages = observation.records.filter { $0.graph == nil }
        guard messages.count >= 25 else {
            throw ValidationError("\(scope.rawValue) received fewer than 25 Temperature samples")
        }
        var previous = 0.0
        for message in messages {
            guard let value = message.temperature,
                message.frameID == frameID,
                message.variance == 0.25,
                let seconds = message.sec,
                Double(observation.observedAtUnixNanos) / 1_000_000_000 - Double(seconds) <= 60,
                value == value.rounded(.towardZero),
                value > previous,
                value > floor
            else {
                throw ValidationError(
                    "\(scope.rawValue) Temperature sample differs from its contract"
                )
            }
            previous = value
        }
    }

    private static func validateRawBytes(
        _ observation: ROS2InteropObservation,
        scope: ROS2InteropScope
    ) throws {
        guard observation.schemaVersion == 1 else {
            throw ValidationError("\(scope.rawValue) raw-byte observation has an unknown schema")
        }
        guard observation.subscriberSucceeded, observation.subscriberError == nil else {
            throw ValidationError("\(scope.rawValue) raw-byte subscriber failed")
        }
        let messages = observation.records.filter { $0.graph == nil }
        guard messages.count >= 5 else {
            throw ValidationError("\(scope.rawValue) received fewer than five raw-byte samples")
        }
        for message in messages {
            guard let data = message.data,
                (1...7).contains(data.count),
                message.dataOffset == 0,
                message.dim?.isEmpty == true,
                data.enumerated().allSatisfy({ $0.element == data.count * 16 + $0.offset })
            else {
                throw ValidationError("\(scope.rawValue) UInt8MultiArray sample is malformed")
            }
        }
    }
}

#if os(Linux)
    private struct ROS2InteropRunner {
        static let base =
            "ros:humble-ros-base@sha256:d9f14e84747bea639a65e00cf871d2c68ae55385d2acf6239614de0cadb41dcc"
        static let imageLabel = "dev.wendy.e2e.ros2-interop"
        static let packageExecutables = [
            ("rtps.test", "./internal/rtps"),
            ("ros2sensor.test", "./internal/agent/ros2sensor"),
        ]

        let repository: URL
        let session: WendyE2ESession
        let nonce = UUID().uuidString.replacingOccurrences(of: "-", with: "").lowercased()

        init(repository: URL) async throws {
            let root = repository.standardizedFileURL.resolvingSymlinksInPath()
            self.repository = root
            self.session = try await WendyE2ESession.begin(
                for: .current,
                workingDirectory: root.path
            )
        }

        func run(pattern: String?, scope: ROS2InteropScope?) async throws {
            let output = FileManager.default.temporaryDirectory
                .appendingPathComponent("wendy-ros2-interop-\(nonce)", isDirectory: true)
            try FileManager.default.createDirectory(
                at: output,
                withIntermediateDirectories: false
            )
            let image = "wendy-rtps-publisher-interop:\(nonce)"
            let label = "\(Self.imageLabel)=\(nonce)"
            let selectedScopes = ROS2InteropScope.selection(scope: scope, pattern: pattern)
            let containers = selectedScopes.map {
                "wendy-rtps-interop-\(nonce)-\($0.rawValue)"
            }
            var failure: (any Error)?

            do {
                try await prepare(output: output, image: image, label: label)
                for (selected, container) in zip(selectedScopes, containers) {
                    try await runPass(
                        selected,
                        pattern: pattern ?? selected.goTestPattern,
                        output: output,
                        image: image,
                        label: label,
                        container: container
                    )
                }
                try Task.checkCancellation()
            } catch {
                failure = error
            }

            let repository = self.repository
            let cleanup = Task.detached {
                try await Self.cleanup(
                    repository: repository,
                    containers: containers,
                    image: image,
                    label: label
                )
            }
            var cleanupSucceeded = false
            do {
                try await cleanup.value
                cleanupSucceeded = true
            } catch {
                if failure == nil { failure = error }
                print("ROS 2 cleanup failed; retained work at \(output.path): \(error)")
            }

            if cleanupSucceeded {
                do {
                    try FileManager.default.removeItem(at: output)
                } catch {
                    if failure == nil { failure = error }
                }
            }

            if let failure { throw failure }
            try Task.checkCancellation()
            print("ROS 2 interoperability scopes passed.")
        }

        private func prepare(output: URL, image: String, label: String) async throws {
            let architecture = try await command(
                ["docker", "info", "--format", "{{.Architecture}}"],
                name: "docker-architecture",
                timeout: 15
            ).trimmingCharacters(in: .whitespacesAndNewlines)
            let goArchitecture: String
            switch architecture {
            case "aarch64", "arm64": goArchitecture = "arm64"
            case "x86_64", "amd64": goArchitecture = "amd64"
            default: throw ValidationError("Unsupported Docker architecture: \(architecture)")
            }

            let buildEnvironment = ROS2InteropCommandEnvironment.goCrossCompile(
                host: ProcessInfo.processInfo.environment,
                architecture: goArchitecture
            )
            for (executable, package) in Self.packageExecutables {
                try await run(
                    [
                        "go", "-C", repository.appendingPathComponent("go").path,
                        "test", "-c", "-o", output.appendingPathComponent(executable).path,
                        package,
                    ],
                    name: "compile-\(executable)",
                    timeout: 240,
                    environment: buildEnvironment
                )
            }

            let subscriber = repository.appendingPathComponent(
                "go/internal/rtps/testdata/ros2_interop_subscriber.py"
            )
            try FileManager.default.copyItem(
                at: subscriber,
                to: output.appendingPathComponent("ros2_interop_subscriber.py")
            )
            let context = output.appendingPathComponent("image-context", isDirectory: true)
            try FileManager.default.createDirectory(at: context, withIntermediateDirectories: false)
            let dockerfile = context.appendingPathComponent("Dockerfile")
            let contents = """
                FROM \(Self.base)
                RUN apt-get update && apt-get install -y --no-install-recommends ros-humble-rmw-cyclonedds-cpp && rm -rf /var/lib/apt/lists/*
                """
            try contents.write(to: dockerfile, atomically: true, encoding: .utf8)
            try await run(
                [
                    "docker", "build", "--quiet", "--label", label, "--tag", image,
                    "--file", dockerfile.path, context.path,
                ],
                name: "image-build",
                timeout: 480
            )
        }

        private func runPass(
            _ scope: ROS2InteropScope,
            pattern: String,
            output: URL,
            image: String,
            label: String,
            container: String
        ) async throws {
            print("=== \(scope.rawValue) ===")
            var createArguments = [
                "docker", "create", "--name", container, "--label", label,
                "--cap-drop=ALL", "--security-opt=no-new-privileges", "--read-only",
                "--tmpfs", "/tmp:rw,nosuid,nodev,size=64m", "-e", "HOME=/tmp",
                "-e", "ROS_LOG_DIR=/tmp/ros-logs", "-e",
                "WENDY_ROS2_INTEROP_SUBSCRIBER=/work/ros2_interop_subscriber.py",
            ]
            createArguments += scope.dockerArguments
            createArguments += [
                "--mount", "type=bind,source=\(output.path),target=/work,readonly",
                image, "/bin/bash", "-c",
                "source /opt/ros/humble/setup.bash && exec /bin/sleep 900",
            ]
            try await run(createArguments, name: "\(scope.rawValue)-create", timeout: 20)
            try await run(
                ["docker", "start", container],
                name: "\(scope.rawValue)-start",
                timeout: 20
            )
            var testEnvironment = scope.testEnvironment
            testEnvironment["WENDY_ROS2_INTEROP_SUBSCRIBER"] =
                "/work/ros2_interop_subscriber.py"
            if let verbose = ProcessInfo.processInfo.environment["WENDY_ROS2_INTEROP_VERBOSE"] {
                testEnvironment["WENDY_ROS2_INTEROP_VERBOSE"] = verbose
            }
            let tests = try await runPackageTests(
                container: container,
                pattern: pattern,
                environment: testEnvironment,
                scope: scope
            )
            let combined = tests.map(\.output).joined(separator: "\n")
            let result = ROS2InteropTestResult(
                succeeds: tests.allSatisfy(\.succeeds),
                exitCode: tests.first(where: { !$0.succeeds })?.exitCode ?? 0,
                timedOut: tests.contains(where: \.timedOut),
                output: combined
            )
            try result.requirePasses(
                pattern == scope.goTestPattern ? scope.requiredTests : [],
                scope: scope
            )
            if pattern == scope.goTestPattern {
                try result.requireSwiftOwnedObservations(scope: scope)
            }
        }

        private func runPackageTests(
            container: String,
            pattern: String,
            environment: [String: String],
            scope: ROS2InteropScope
        ) async throws -> [ROS2InteropTestResult] {
            var results: [ROS2InteropTestResult] = []
            for (executable, _) in Self.packageExecutables {
                var args = ["docker", "exec"]
                for (key, value) in environment.sorted(by: { $0.key < $1.key }) {
                    args += ["--env", "\(key)=\(value)"]
                }
                args += [
                    container, "/bin/bash", "-c",
                    "source /opt/ros/humble/setup.bash && exec \"$@\"",
                    "ros2-interop", "/work/\(executable)", "-test.run", pattern, "-test.v",
                    "-test.count=1", "-test.timeout", "900s",
                ]
                let result = try await session.run(
                    executable: args[0],
                    arguments: Array(args.dropFirst()),
                    timeoutSeconds: 900
                )
                let output = result.stdout + result.stderr
                print(output, terminator: output.hasSuffix("\n") || output.isEmpty ? "" : "\n")
                results.append(
                    ROS2InteropTestResult(
                        succeeds: result.status.isSuccess,
                        exitCode: result.status.exitCode,
                        timedOut: result.timedOut,
                        output: output
                    )
                )
                if !result.status.isSuccess || result.timedOut {
                    throw ValidationError("\(scope.rawValue) failed in \(executable)")
                }
            }
            return results
        }

        private static func cleanup(
            repository: URL,
            containers: [String],
            image: String,
            label: String
        ) async throws {
            let session = try await WendyE2ESession.begin(
                for: .current,
                workingDirectory: repository.path
            )
            var failures: [String] = []
            for container in containers {
                do {
                    try await removeOwned(
                        session: session,
                        kind: "container",
                        name: container,
                        label: label
                    )
                } catch {
                    failures.append("container \(container): \(error)")
                }
            }
            do {
                try await removeOwned(session: session, kind: "image", name: image, label: label)
            } catch {
                failures.append("image \(image): \(error)")
            }
            guard failures.isEmpty else {
                throw ValidationError(failures.joined(separator: "; "))
            }
        }

        private static func removeOwned(
            session: WendyE2ESession,
            kind: String,
            name: String,
            label: String
        ) async throws {
            let inspection = try await session.run(
                executable: "docker",
                arguments: [kind, "inspect", name],
                timeoutSeconds: 15
            )
            if !inspection.status.isSuccess, inspection.stderr.contains("No such") { return }
            try inspection.requireSuccess()
            guard
                let objects = try JSONSerialization.jsonObject(
                    with: Data(inspection.stdout.utf8)
                ) as? [[String: Any]],
                let config = objects.first?["Config"] as? [String: Any],
                let labels = config["Labels"] as? [String: String],
                labels[imageLabel]
                    == label.split(separator: "=", maxSplits: 1).last.map(String.init)
            else { throw ValidationError("refusing to remove unowned Docker \(kind) \(name)") }
            let noun = kind == "container" ? "container" : "image"
            let removal = try await session.run(
                executable: "docker",
                arguments: [noun, "rm", "--force", name],
                timeoutSeconds: 20
            )
            try removal.requireSuccess()
        }

        @discardableResult
        private func run(
            _ arguments: [String],
            name: String,
            timeout: Int,
            environment: [String: String]? = nil
        ) async throws -> WendyE2EShellResult {
            let result = try await session.run(
                executable: arguments[0],
                arguments: Array(arguments.dropFirst()),
                environment: environment,
                timeoutSeconds: timeout
            )
            let text = result.stdout + result.stderr
            guard result.status.isSuccess, !result.timedOut else {
                if !text.isEmpty { print(text, terminator: text.hasSuffix("\n") ? "" : "\n") }
                throw ValidationError(
                    "\(name) failed with exit \(String(describing: result.status.exitCode))"
                )
            }
            return result
        }

        private func command(
            _ arguments: [String],
            name: String,
            timeout: Int
        ) async throws -> String {
            let result = try await run(arguments, name: name, timeout: timeout)
            return result.stdout
        }
    }

    private final class ROS2InteropSignalCancellation: @unchecked Sendable {
        private var sources: [any DispatchSourceSignal] = []
        private let restoreHandlers: () -> Void
        private var restored = false
        private var pending = false
        private var operation: Task<Void, any Error>?
        private let lock = NSLock()

        init() {
            let oldInterrupt = signal(SIGINT, SIG_IGN)
            let oldTermination = signal(SIGTERM, SIG_IGN)
            restoreHandlers = {
                signal(SIGINT, oldInterrupt)
                signal(SIGTERM, oldTermination)
            }
            sources = [SIGINT, SIGTERM].map { number in
                let source = DispatchSource.makeSignalSource(signal: number, queue: .global())
                source.setEventHandler { [weak self] in self?.cancel() }
                source.resume()
                return source
            }
        }

        func install(_ operation: Task<Void, any Error>) {
            lock.lock()
            self.operation = operation
            let cancel = pending
            lock.unlock()
            if cancel { operation.cancel() }
        }

        private func cancel() {
            lock.lock()
            pending = true
            let operation = self.operation
            lock.unlock()
            operation?.cancel()
        }

        func restore() {
            lock.lock()
            defer { lock.unlock() }
            guard !restored else { return }
            restored = true
            for source in sources { source.cancel() }
            restoreHandlers()
        }

        deinit { restore() }
    }
#endif
