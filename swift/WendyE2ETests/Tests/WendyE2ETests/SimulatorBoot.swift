import Foundation
import WendyE2ETesting

#if os(macOS) || os(Linux)
    extension SimulatorStorage {
        struct Guest: Decodable, Equatable {
            let deviceType, cpuArchitecture, osVersion, version: String

            enum CodingKeys: String, CodingKey {
                case deviceType, cpuArchitecture, osVersion, version, os
            }

            init(from decoder: any Decoder) throws {
                let info = try decoder.container(keyedBy: CodingKeys.self)
                deviceType = try info.decode(String.self, forKey: .deviceType)
                cpuArchitecture = try info.decode(String.self, forKey: .cpuArchitecture)
                osVersion = try info.decode(String.self, forKey: .osVersion)
                version = try info.decode(String.self, forKey: .version)
                guard try info.decode(String.self, forKey: .os).lowercased() == "wendyos",
                    deviceType == "vm-arm64", cpuArchitecture == "arm64",
                    osVersion == "WendyOS-0.21.0",
                    !version.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
                else { throw AppTerminalError("Unexpected released guest identity") }
            }
        }

        func requireDuplicateStart(exit: Int?, stdout: String, stderr: String) throws {
            let message = "VM \"" + name + "\" is already running"
            guard (exit == 0 && stdout.contains(message)) || (exit == 1 && stderr.contains(message))
            else {
                throw AppTerminalError("Duplicate start did not report the named running guest")
            }
        }

        func dataNeedsRecovery() throws -> Bool {
            let handle = try FileHandle(forReadingFrom: disk)
            defer { try? handle.close() }
            // Partition 5 in this exact pinned image. Growth changes its end only.
            try handle.seek(toOffset: 13_371_392 * 512 + 1024)
            let block = try handle.read(upToCount: 1024) ?? Data()
            return try Self.needsRecovery(block)
        }

        static func needsRecovery(_ block: Data) throws -> Bool {
            guard block.count == 1024, block[0x38] == 0x53, block[0x39] == 0xef,
                block[0x5c] & 4 != 0
            else {
                throw AppTerminalError(
                    "Expected the released image's journaled ext4 data filesystem"
                )
            }
            return block[0x60] & 4 != 0
        }
    }
#endif

#if os(Linux)
    extension SimulatorStorage {
        var startArguments: [String] {
            [
                "vm", "start", name, "--net", "user", "--port", "25151",
                "--memory", "4096", "--cpus", "4", "--detach",
            ]
        }

        func boots(_ cli: WendyE2ESession, original: Identity, portCheck: String) async throws {
            let start = startArguments
            var previousProcess: SimulatorProcess.Birth?
            var previousGuest: Guest?
            for boot in 0..<2 {
                _ = try await run(cli, start)
                let state = try JSONDecoder().decode(
                    SimulatorProcess.State.self,
                    from: Data(contentsOf: machine.appendingPathComponent("state.json"))
                )
                let process = try SimulatorProcess(pid: state.pid, storage: self, mac: original.mac)
                try JSONEncoder().encode(process.birth).write(
                    to: processReceipt,
                    options: .withoutOverwriting
                )
                print("Simulator QEMU PID \(state.pid), start ticks \(process.birth.ticks)")
                guard state.mac == original.mac, state.netMode == "user", state.agentPort == 25151,
                    try runLocked(), try hasQMPSocket()
                else { throw AppTerminalError("Simulator state, QMP socket or run lock differs") }
                try await inventory(cli, .running(state.pid))
                let info = try await run(
                    cli,
                    ["--device", "vm:" + name, "device", "info", "--json"],
                    timeout: 325
                )
                let guest = try JSONDecoder().decode(Guest.self, from: Data(info.stdout.utf8))
                if boot == 0 {
                    previousProcess = process.birth
                    previousGuest = guest
                    let duplicate = try await run(cli, start, exits: [0, 1])
                    try requireDuplicateStart(
                        exit: duplicate.status.exitCode,
                        stdout: duplicate.stdout,
                        stderr: duplicate.readableStderr
                    )
                    let refused = try await run(cli, ["vm", "rm", name], exits: [1])
                    guard refused.readableStderr.contains(name),
                        refused.readableStderr.contains("is running")
                    else { throw AppTerminalError("Running removal omitted the expected refusal") }
                    try await inventory(cli, .running(state.pid))
                } else {
                    guard process.birth != previousProcess, guest == previousGuest else {
                        throw AppTerminalError(
                            "Second boot must have a fresh process and the same released Agent"
                        )
                    }
                }
                guard try emulatorPIDs() == [state.pid], try !process.exited(milliseconds: 0),
                    try identity() == original, try dataNeedsRecovery()
                else {
                    throw AppTerminalError(
                        "Expected one live owned emulator and active disk journal"
                    )
                }
                let stopped = try await run(cli, ["vm", "stop", name], timeout: 315)
                guard stopped.stdout.contains("Stopped VM"),
                    try process.exited(milliseconds: 2_000),
                    try !runLocked(), try emulatorPIDs().isEmpty, try identity() == original,
                    try !dataNeedsRecovery()
                else {
                    throw AppTerminalError(
                        "Simulator did not close its original process, lock and data journal"
                    )
                }
                try FileManager.default.removeItem(at: processReceipt)
                try await cli.sh(portCheck)
                try await inventory(cli, .stopped)
                if boot == 0 {
                    _ = try await run(cli, ["vm", "stop", name])
                    guard try identity() == original else {
                        throw AppTerminalError("Repeated stop changed storage")
                    }
                }
            }
        }
    }
#endif
