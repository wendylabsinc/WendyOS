import Foundation
import WendyE2ETesting

#if os(Linux)
    /// Runs the disposable DHCP peers and packet observations owned by the camera fixture.
    struct CameraDHCPPeer: Sendable {
        let cli: WendyE2ESession
        let tool: String
        let root: URL
        let callback: String

        private var ip: String { root.appending(path: "bin/ip").path }
        private var tcpdump: String { root.appending(path: "bin/tcpdump").path }
        private var busybox: String { root.appending(path: "busybox").path }
        private var dnsmasq: String { root.appending(path: "bin/dnsmasq").path }

        private struct CommandResult: Sendable {
            let exit: WendyE2EProcessExit
            let stdout, stderr: Data
        }

        private struct ServerResult<Value: Sendable>: Sendable {
            let value: Value
            let exit: WendyE2EProcessExit
            let stderr: Data
        }

        private func command(
            _ executable: String,
            _ arguments: [String],
            seconds: Int
        ) async throws -> CommandResult {
            try await cli.withProcess(
                executable: executable,
                arguments: arguments,
                timeoutSeconds: Double(seconds)
            ) { child in
                let exit = try await child.wait(deadline: .now + .seconds(seconds + 2))
                return CommandResult(
                    exit: exit,
                    stdout: Data(try await child.stdoutSnapshot()),
                    stderr: Data(try await child.stderrSnapshot())
                )
            }
        }

        private func requireSuccess(
            _ result: CommandResult,
            _ description: String
        ) throws -> Data {
            guard result.exit.isSuccess else {
                let stderr = String(decoding: result.stderr, as: UTF8.self)
                throw CameraDHCPExchange.Invalid(
                    "\(description) failed (\(result.exit)): \(stderr)"
                )
            }
            return result.stdout
        }

        private func topology() async throws {
            let output = try requireSuccess(
                await command(tool, ["camera-dhcp-fixture", "topology"], seconds: 110),
                "camera DHCP topology"
            )
            _ = try JSONSerialization.jsonObject(with: output)
        }

        private func ipJSON(
            _ namespace: String,
            _ arguments: [String]
        ) async throws -> [[String: Any]] {
            let output = try requireSuccess(
                await command(ip, ["-n", namespace, "-j"] + arguments, seconds: 4),
                "ip -n \(namespace) \(arguments)"
            )
            guard let rows = try JSONSerialization.jsonObject(with: output) as? [[String: Any]]
            else {
                throw CameraDHCPExchange.Invalid("Malformed ip JSON for \(namespace) \(arguments)")
            }
            return rows
        }

        private func addresses(_ namespace: String, _ device: String) async throws -> [String] {
            let topologyOutput = try requireSuccess(
                await command(tool, ["camera-dhcp-fixture", "topology"], seconds: 110),
                "camera DHCP topology"
            )
            guard
                let topology = try JSONSerialization.jsonObject(with: topologyOutput)
                    as? [String: [String: [String: Any]]],
                let expected = topology[namespace]?[device]
            else { throw CameraDHCPExchange.Invalid("Missing \(namespace)/\(device) topology row") }

            let rows = try await ipJSON(namespace, ["addr", "show", "dev", device])
            guard rows.count == 1, let row = rows.first,
                row["ifname"] as? String == expected["ifname"] as? String,
                row["ifindex"] as? Int == expected["ifindex"] as? Int,
                row["address"] as? String == expected["address"] as? String,
                let flags = row["flags"] as? [String], Set(["UP", "LOWER_UP"]).isSubset(of: flags),
                let entries = row["addr_info"] as? [[String: Any]],
                entries.allSatisfy({ ["inet", "inet6"].contains($0["family"] as? String ?? "") })
            else {
                throw CameraDHCPExchange.Invalid(
                    "Address dump lost the owned link \(namespace)/\(device)"
                )
            }
            return entries.compactMap { entry in
                guard entry["family"] as? String == "inet",
                    let local = entry["local"] as? String,
                    let prefix = entry["prefixlen"] as? Int
                else { return nil }
                return "\(local)/\(prefix)"
            }
        }

        private func stillRunning(_ process: WendyE2ELiveProcess) async throws -> Bool {
            do {
                _ = try await process.wait(deadline: .now + .milliseconds(5))
                return false
            } catch WendyE2ELiveProcessError.deadlineExceeded {
                return true
            }
        }

        private func pause() async throws {
            try await Task.sleep(for: .milliseconds(100))
        }

        private func createLog(_ label: String, _ suffix: String) throws -> URL {
            let url = root.appending(path: "\(label).\(suffix).log")
            guard !FileManager.default.fileExists(atPath: url.path) else {
                throw CameraDHCPExchange.Invalid("Already used camera DHCP \(suffix) log")
            }
            guard FileManager.default.createFile(atPath: url.path, contents: Data()) else {
                throw CameraDHCPExchange.Invalid("Cannot create camera DHCP \(suffix) log")
            }
            return url
        }

        private func save(_ bytes: [UInt8], to url: URL) throws {
            try Data(bytes).write(to: url)
        }

        func client(_ label: String, noLease: Bool = false) async throws -> Data? {
            try await topology()
            let capturePath = root.appending(path: "\(label).pcap")
            guard !FileManager.default.fileExists(atPath: capturePath.path) else {
                throw CameraDHCPExchange.Invalid("Already used capture phase")
            }
            let captureLog = try createLog(label, "capture")
            try await cli.withProcess(
                executable: tcpdump,
                arguments: [
                    "-Z", "root", "-U", "-p", "-n", "-i", "camera0", "-s", "0", "-w",
                    capturePath.path,
                    "udp and (port 67 or port 68)",
                ],
                timeoutSeconds: 110
            ) { capture in
                let readyBy = ContinuousClock.now + .seconds(5)
                var listening = false
                while ContinuousClock.now < readyBy {
                    let diagnostic = try await capture.stderrSnapshot()
                    if String(decoding: diagnostic, as: UTF8.self).contains("listening on") {
                        listening = true
                        break
                    }
                    guard try await stillRunning(capture) else {
                        throw CameraDHCPExchange.Invalid(
                            String(decoding: diagnostic, as: UTF8.self)
                        )
                    }
                    try await pause()
                }
                guard listening else {
                    throw CameraDHCPExchange.Invalid("Timed out waiting for tcpdump")
                }

                let outputLog = try createLog(label, "client")
                let arguments = [
                    "netns", "exec", "camclient", busybox, "udhcpc", "-i", "client0",
                    "-f", "-n", "-q", "-B", "-t", noLease ? "3" : "42", "-T", "2", "-s", callback,
                ]
                var clientEnvironment = cli.env
                clientEnvironment["WENDY_E2E_CAMERA_DHCP_TOOL"] = tool
                let clientResult = try await cli.withProcess(
                    executable: ip,
                    arguments: arguments,
                    environment: clientEnvironment,
                    timeoutSeconds: noLease ? 12 : 92
                ) { client in
                    let exit = try await client.wait(deadline: .now + .seconds(noLease ? 12 : 92))
                    let stdout = try await client.stdoutSnapshot()
                    let stderr = try await client.stderrSnapshot()
                    // This log is diagnostic only; the two original streams remain separately
                    // available in the session recording.
                    try save(stdout + stderr, to: outputLog)
                    return exit
                }
                guard clientResult.code == (noLease ? 1 : 0), clientResult.signal == 0,
                    !clientResult.timedOut
                else { throw CameraDHCPExchange.Invalid("udhcpc \(label) exited \(clientResult)") }

                try await Task.sleep(for: .milliseconds(1_200))
                guard try await stillRunning(capture) else {
                    throw CameraDHCPExchange.Invalid("Capture exited before the observation ended")
                }
                try await capture.signal(SIGINT, deadline: .now + .seconds(2))
                let captureExit = try await capture.wait(deadline: .now + .seconds(4))
                guard captureExit.code == 0, captureExit.signal == 0, !captureExit.timedOut else {
                    throw CameraDHCPExchange.Invalid("tcpdump exit \(captureExit)")
                }
                try save(try await capture.stderrSnapshot(), to: captureLog)
            }

            let diagnostic = try String(contentsOf: captureLog, encoding: .utf8)
            guard diagnostic.split(separator: "\n").contains("0 packets dropped by kernel") else {
                throw CameraDHCPExchange.Invalid("tcpdump reported packet loss: \(diagnostic)")
            }
            if noLease {
                guard
                    !FileManager.default.fileExists(
                        atPath: root.appending(path: "bound.json").path
                    ),
                    try await addresses("camclient", "client0").isEmpty
                else { throw CameraDHCPExchange.Invalid("Client bound after DHCP was disabled") }
                return nil
            }
            let boundURL = root.appending(path: "bound.json")
            let bound = try Data(contentsOf: boundURL)
            struct Lease: Decodable { let address: String }
            let lease = try JSONDecoder().decode(Lease.self, from: bound)
            guard try await addresses("camclient", "client0") == [lease.address + "/24"] else {
                throw CameraDHCPExchange.Invalid("Callback and client netlink differ")
            }
            return bound
        }

        func freshClient(address: String, mac: String) async throws {
            try await topology()
            _ = try requireSuccess(
                await command(
                    ip,
                    ["-n", "camclient", "addr", "del", address + "/24", "dev", "client0"],
                    seconds: 3
                ),
                "remove client address"
            )
            for arguments in [["down"], ["address", mac], ["up"]] {
                _ = try requireSuccess(
                    await command(
                        ip,
                        ["-n", "camclient", "link", "set", "dev", "client0"] + arguments,
                        seconds: 3
                    ),
                    "reset client link"
                )
            }
            try FileManager.default.removeItem(at: root.appending(path: "bound.json"))
            let deadline = ContinuousClock.now + .seconds(5)
            while ContinuousClock.now < deadline {
                let current = try await ipJSON("camclient", ["link", "show", "client0"])
                if try await addresses("camclient", "client0").isEmpty,
                    current.first?["address"] as? String == mac
                {
                    return
                }
                try await pause()
            }
            throw CameraDHCPExchange.Invalid("Timed out waiting for fresh client identity")
        }

        func withCompetingServer<Result: Sendable>(
            _ label: String,
            body: @Sendable (WendyE2ELiveProcess) async throws -> Result
        ) async throws -> Result {
            try await topology()
            let lease = root.appending(path: "\(label).leases").path
            let pid = root.appending(path: "\(label).pid").path
            let log = try createLog(label, "dnsmasq")
            let result = try await cli.withProcess(
                executable: ip,
                arguments: [
                    "netns", "exec", "camother", dnsmasq, "--keep-in-foreground",
                    "--conf-file=/dev/null",
                    "--port=0", "--bind-interfaces", "--interface=other0", "--except-interface=lo",
                    "--user=root", "--group=root",
                    "--dhcp-range=192.0.2.50,192.0.2.149,255.255.255.0,5m", "--dhcp-broadcast",
                    "--no-ping",
                    "--dhcp-option=3", "--dhcp-option=6", "--dhcp-leasefile=" + lease,
                    "--pid-file=" + pid, "--log-dhcp",
                ],
                timeoutSeconds: 240
            ) { process in
                let deadline = ContinuousClock.now + .seconds(5)
                while ContinuousClock.now < deadline {
                    guard try await stillRunning(process) else {
                        let output = String(
                            decoding: try await process.stderrSnapshot(),
                            as: UTF8.self
                        )
                        throw CameraDHCPExchange.Invalid("dnsmasq exited before binding: \(output)")
                    }
                    if try await ownsDHCPv4Socket(pid: await process.pid) {
                        let value = try await body(process)
                        let exit = try await process.wait(deadline: .now + .seconds(8))
                        let stderr = Data(try await process.stderrSnapshot())
                        return ServerResult(value: value, exit: exit, stderr: stderr)
                    }
                    try await pause()
                }
                throw CameraDHCPExchange.Invalid("Timed out waiting for competing DHCP server")
            }
            guard result.exit.isSuccess else {
                throw CameraDHCPExchange.Invalid("Competing server failed to stop: \(result.exit)")
            }
            try save(Array(result.stderr), to: log)
            return result.value
        }

        private func ownsDHCPv4Socket(pid: Int32) async throws -> Bool {
            let processRoot = URL(fileURLWithPath: "/proc/\(pid)")
            let descriptors = processRoot.appending(path: "fd")
            let urls = try FileManager.default.contentsOfDirectory(
                at: descriptors,
                includingPropertiesForKeys: nil
            )
            var targets = Set<String>()
            for url in urls {
                if let target = try? FileManager.default.destinationOfSymbolicLink(atPath: url.path)
                {
                    targets.insert(target)
                }
            }
            let udp = try String(
                contentsOf: processRoot.appending(path: "net/udp"),
                encoding: .utf8
            )
            for line in udp.split(whereSeparator: \.isNewline).dropFirst() {
                let fields = line.split(whereSeparator: \.isWhitespace)
                if fields.count > 9, fields[1].hasSuffix(":0043"),
                    targets.contains("socket:[\(fields[9])]")
                {
                    return true
                }
            }
            return false
        }
    }
#else
    struct CameraDHCPPeer: Sendable {
        init(cli: WendyE2ESession, tool: String, root: URL, callback: String) {}

        func client(_ label: String, noLease: Bool = false) async throws -> Data? {
            throw CameraDHCPExchange.Invalid("The isolated camera DHCP fixture requires Linux")
        }

        func freshClient(address: String, mac: String) async throws {
            throw CameraDHCPExchange.Invalid("The isolated camera DHCP fixture requires Linux")
        }

        func withCompetingServer<Result: Sendable>(
            _ label: String,
            body: @Sendable (WendyE2ELiveProcess) async throws -> Result
        ) async throws -> Result {
            throw CameraDHCPExchange.Invalid("The isolated camera DHCP fixture requires Linux")
        }
    }
#endif
