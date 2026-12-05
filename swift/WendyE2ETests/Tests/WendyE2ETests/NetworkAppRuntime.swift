import Foundation
import WendyE2ETesting

enum NetworkAppRuntime {
    enum Failure: Error, CustomStringConvertible {
        case invalidObservation(String)

        var description: String {
            switch self {
            case .invalidObservation(let reason): reason
            }
        }
    }

    private struct TaskReceipt: Decodable {
        let process: [Int]
        let shim: [Int]
    }

    private static func fail(_ message: String) -> Failure { .invalidObservation(message) }

    private static func require(_ condition: Bool, _ message: String) throws {
        guard condition else { throw fail(message) }
    }

    static func processIdentities(in text: String) throws -> [[Int]] {
        let receipt: TaskReceipt
        do { receipt = try JSONDecoder().decode(TaskReceipt.self, from: Data(text.utf8)) } catch {
            throw fail("invalid task receipt: \(error)")
        }
        let identities = [receipt.process, receipt.shim]
        guard identities.allSatisfy({ $0.count == 2 && $0[0] > 1 && $0[1] > 0 }) else {
            throw fail("invalid task process identity")
        }
        return identities
    }

    static func verifyEmpty(_ cli: WendyE2ESession) async throws {
        #if os(Linux)
            guard cli.machine.isLocal && cli.machine.os == .linux else {
                throw fail("network cleanup verification requires a local Linux CLI")
            }
            let prefix = ["--address", "/run/containerd/containerd.sock", "--namespace", "default"]
            let taskOutput = try await ManagedNetworkObservation.command(
                cli,
                "ctr",
                prefix + ["tasks", "ls"]
            )
            try requireNoTasks(taskOutput)
            let containerOutput = try await ManagedNetworkObservation.command(
                cli,
                "ctr",
                prefix + ["containers", "ls", "-q"]
            )
            try require(
                containerOutput.isEmpty,
                "residual containerd containers"
            )

            guard let workingDirectory = cli.workingDirectory else {
                throw fail("missing network scenario working directory")
            }
            let receipts = try FileManager.default.contentsOfDirectory(
                atPath: workingDirectory
            ).filter { $0.hasSuffix(".task.json") }
            for name in receipts {
                let path = URL(fileURLWithPath: workingDirectory).appendingPathComponent(name)
                let text: String
                do { text = try String(contentsOf: path, encoding: .utf8) } catch {
                    throw fail("cannot read task receipt \(name): \(error)")
                }
                for (label, saved) in zip(["task", "shim"], try processIdentities(in: text)) {
                    try await waitForRetirement(saved, label: "\(name) \(label)")
                }
            }

            for port in [18080, 8080] {
                let listeners = try await ManagedNetworkObservation.command(
                    cli,
                    "ss",
                    ["-H", "-lnt", "sport = :\(port)"]
                )
                try require(
                    listeners.isEmpty,
                    "residual listener on port \(port)"
                )
            }
        #else
            throw fail("network cleanup verification requires Linux")
        #endif
    }

    #if os(Linux)
        private static func currentIdentity(_ pid: Int) throws -> [Int]? {
            let path = "/proc/\(pid)"
            guard FileManager.default.fileExists(atPath: path) else { return nil }
            do {
                guard let ticks = Int(exactly: try HTTPAppFixture.taskStartTicks(pid)) else {
                    throw fail("invalid process birth time for \(pid)")
                }
                return [pid, ticks]
            } catch {
                guard !FileManager.default.fileExists(atPath: path) else { throw error }
                return nil
            }
        }

        private static func waitForRetirement(_ saved: [Int], label: String) async throws {
            for _ in 0..<20 {
                let current = try currentIdentity(saved[0])
                try require(current != saved, "surviving \(label) process \(saved[0])")
                if current != saved { return }
                try await Task.sleep(for: .milliseconds(100))
            }
            throw fail("\(label) process \(saved[0]) survived removal")
        }

        private static func requireNoTasks(_ output: String) throws {
            let rows = output.split(whereSeparator: \.isNewline)
            guard
                rows.first?.split(whereSeparator: \.isWhitespace).map(String.init)
                    == ["TASK", "PID", "STATUS"]
            else { throw fail("unknown private containerd task inventory") }
            try require(rows.count == 1, "residual containerd tasks")
        }
    #endif
}
