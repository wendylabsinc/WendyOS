#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting

    struct SimulatorBootControls {
        @Test func validatesReleaseIdentityAndJournalFlags() throws {
            let record = [
                "deviceType": "vm-arm64", "cpuArchitecture": "arm64", "osVersion": "WendyOS-0.21.0",
                "version": "agent-1", "os": "WendyOS",
            ]
            func decode(_ info: [String: String]) throws -> SimulatorStorage.Guest {
                try JSONDecoder().decode(
                    SimulatorStorage.Guest.self,
                    from: JSONEncoder().encode(info)
                )
            }
            let info = try decode(record)
            #expect(try decode(record.merging(["containerStorage": "changed"]) { $1 }) == info)
            for (key, value) in [
                ("deviceType", "host"), ("cpuArchitecture", "amd64"), ("osVersion", "other"),
                ("version", " "), ("os", "linux"),
            ] {
                #expect(throws: (any Error).self) {
                    try decode(record.merging([key: value]) { $1 })
                }
            }
            var block = Data(repeating: 0, count: 1024)
            block[0x38] = 0x53
            block[0x39] = 0xef
            block[0x5c] = 4
            #expect(try !SimulatorStorage.needsRecovery(block))
            block[0x60] = 4
            #expect(try SimulatorStorage.needsRecovery(block))
            block[0x5c] = 0
            #expect(throws: AppTerminalError.self) { try SimulatorStorage.needsRecovery(block) }
            block[0x5c] = 4
            block[0x38] = 0
            #expect(throws: AppTerminalError.self) { try SimulatorStorage.needsRecovery(block) }
            #expect(throws: AppTerminalError.self) { try SimulatorStorage.needsRecovery(Data()) }
        }

        @Test func bindsDuplicateStartToExitStreamAndRunningInventory() throws {
            let s = try SimulatorStorage(
                name: "e2e-01234567-89a",
                parent: URL(fileURLWithPath: "/tmp")
            )
            let msg = "VM \"" + s.name + "\" is already running."
            try s.requireDuplicateStart(exit: 0, stdout: msg, stderr: "")
            try s.requireDuplicateStart(exit: 1, stdout: "", stderr: msg)
            for (code, out, err) in [
                (0, "", msg), (1, msg, ""), (2, msg, msg), (1, "", "VM other is already running"),
            ] {
                #expect(throws: AppTerminalError.self) {
                    try s.requireDuplicateStart(exit: code, stdout: out, stderr: err)
                }
            }
            let row: [String: Any] = [
                "name": s.name, "version": "0.21.0", "source": "release", "arch": "arm64",
                "state": "running", "pid": 77, "address": "127.0.0.1:25151",
            ]
            func rows(_ values: [[String: Any]]) throws -> Data {
                try JSONSerialization.data(withJSONObject: values)
            }
            try s.verifyInventory(rows([row]), .running(77))
            for bad in [
                [row, row], [row.merging(["pid": 78]) { $1 }],
                [row.merging(["address": "127.0.0.1:1"]) { $1 }],
            ] {
                #expect(throws: AppTerminalError.self) {
                    try s.verifyInventory(rows(bad), .running(77))
                }
            }
        }
    }
#endif

#if os(Linux)
    import Glibc

    extension SimulatorStorage {
        func checkInterruptedStart(work: String, mac: String, hasReceipt: Bool) throws {
            let files = FileManager.default
            let pids = try emulatorPIDs()
            try #require(pids.count == 1)
            let pid = try #require(pids.first)
            let child = try SimulatorProcess(pid: pid, storage: self, mac: mac)
            let marker = root.appendingPathComponent("scenario-owner")
            let lock = machine.appendingPathComponent("run.lock")
            let state = machine.appendingPathComponent("state.json")
            let originalState = try Data(contentsOf: state)

            // Always restore each provisional input before unwinding to the real after-hook.
            func replace(_ url: URL, by data: Data, check: () throws -> Void) throws {
                let prior = try Data(contentsOf: url)
                try data.write(to: url, options: .atomic)
                do { try check() } catch {
                    try prior.write(to: url, options: .atomic)
                    throw error
                }
                try prior.write(to: url, options: .atomic)
            }
            func refusal(_ expected: String) throws {
                do {
                    try cleanup(work: work)
                    throw AppTerminalError("Expected ownership refusal")
                } catch let error as AppTerminalError {
                    try #require(error.description == expected)
                }
                let exited = try child.exited(milliseconds: 0)
                try #require(!exited)
            }

            func withSeparateLock(_ body: () throws -> Void) throws {
                let saved = machine.appendingPathComponent("control-original.lock")
                try files.moveItem(at: lock, to: saved)
                do {
                    try Data().write(to: lock, options: .withoutOverwriting)
                    try body()
                } catch {
                    if files.fileExists(atPath: lock.path) { try files.removeItem(at: lock) }
                    try files.moveItem(at: saved, to: lock)
                    throw error
                }
                try files.removeItem(at: lock)
                try files.moveItem(at: saved, to: lock)
            }

            if hasReceipt {
                try JSONEncoder().encode(child.birth).write(
                    to: processReceipt,
                    options: .withoutOverwriting
                )
                for bad in [
                    SimulatorProcess.Birth(pid: pid + 1, ticks: child.birth.ticks),
                    SimulatorProcess.Birth(pid: pid, ticks: child.birth.ticks + 1),
                ] {
                    try replace(processReceipt, by: JSONEncoder().encode(bad)) {
                        try refusal("QEMU PID or birth differs from receipt")
                    }
                }
                // A second open description retains the run lock after QEMU exits.
                // Keep the original file for restoration even if this control fails.
                try withSeparateLock {
                    let handle = try FileHandle(forReadingFrom: lock)
                    defer { try? handle.close() }
                    try #require(flock(handle.fileDescriptor, LOCK_EX | LOCK_NB) == 0)
                    do {
                        try cleanup(work: work)
                        throw AppTerminalError("Expected held lock after exit")
                    } catch let error as AppTerminalError {
                        try #require(
                            error.description == "Simulator run lock remains held after exit"
                        )
                    }
                    let exited = try child.exited(milliseconds: 0)
                    try #require(exited)
                    try requireOwner(work: work)
                }
            } else {
                try replace(marker, by: Data("another scenario".utf8)) {
                    try refusal("Simulator root belongs to another scenario")
                }
                var changed = try #require(
                    JSONSerialization.jsonObject(with: originalState) as? [String: Any]
                )
                changed["pid"] = pid + 1
                try replace(state, by: JSONSerialization.data(withJSONObject: changed)) {
                    try refusal("Unreceipted QEMU lacks matching locked state")
                }
                try withSeparateLock { try refusal("Unreceipted QEMU lacks matching locked state") }
            }
            try cleanup(work: work)
            let exited = try child.exited(milliseconds: 0)
            try #require(exited)
            try #require(!files.fileExists(atPath: root.path))
        }
    }

#endif
