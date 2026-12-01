import Foundation
import Testing
import WendyE2ETesting

@Suite
struct `'wendy agent'` {
    /**
     Waiting for a local task returns its model-generated result. Retrying the same
     request returns that task, and reusing its ID for different input conflicts.
     After a clean service restart, get, send and tasks still agree on the single
     completed task and its original artifact.
     */
    @Test(
        .enabled(
            if: LocalChatFixture.enabled
                && ProcessInfo.processInfo.environment["WENDY_E2E_AGENT_SERVICE"] == "true"
        )
    )
    func `retains a completed task and its request ID across a service restart`() async throws {
        let fixture = LocalChatFixture(turn: .service)
        try await fixture.scenario.run(authenticated: false, isolation: .perTest) { cli, _ in
            let directory = try await fixture.runAgentService(cli)
            func read<T: Decodable>(_ type: T.Type, _ name: String) throws -> T {
                try JSONDecoder().decode(
                    type,
                    from: Data(contentsOf: directory.appendingPathComponent(name))
                )
            }
            func contents(_ name: String) throws -> String {
                try String(contentsOf: directory.appendingPathComponent(name), encoding: .utf8)
            }

            let empty = try read(Inventory.self, "empty.stdout")
            #expect(empty.tasks.isEmpty && empty.totalSize == 0)
            let task = try read(AgentTask.self, "submitted.stdout")
            #expect(task.status.state == "TASK_STATE_COMPLETED")
            let submitted = "Task \(task.id.uuidString.lowercased()) submitted."
            for label in ["submitted", "replayed", "restored-replay"] {
                #expect(try contents(label + ".stderr").contains(submitted))
            }
            try #require(task.artifacts.count == 1 && task.artifacts[0].parts.count == 1)
            #expect(task.artifacts[0].name == "result")
            let result = task.artifacts[0].parts[0].text
            #expect(!result.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
            let wire = try read(LocalChatObservation.Wire.self, "wire.json")
            #expect(wire.model == "qwen2.5:0.5b" && wire.done && wire.finishes == ["stop"])
            #expect(result.utf8.elementsEqual(wire.chunks.joined().utf8))
            let requests = try contents("ollama.log").split(separator: "\n").filter {
                $0.hasPrefix("[GIN]") && $0.contains("POST")
                    && $0.hasSuffix("\"/v1/chat/completions\"")
            }
            #expect(requests.count == 1)

            #expect(try read(AgentTask.self, "replayed.stdout") == task)
            #expect(try contents("conflict.stderr").contains("agent returned HTTP 409"))
            let conflictExit = try #require(
                Int(try contents("conflict.exit").trimmingCharacters(in: .whitespacesAndNewlines))
            )
            #expect(conflictExit == 1)
            let original = try read(Inventory.self, "retained.stdout")
            #expect(original.tasks == [task] && original.totalSize == 1)

            let first = try read(StoppedService.self, "first-service.stopped.json")
            let replacement = try read(StoppedService.self, "restarted-service.stopped.json")
            #expect(first.pid != replacement.pid && first.port == replacement.port)
            #expect(try read(AgentTask.self, "retrieved.stdout") == task)
            #expect(try read(AgentTask.self, "restored-replay.stdout") == task)
            let restored = try read(Inventory.self, "restored-list.stdout")
            #expect(restored.tasks == [task] && restored.totalSize == 1)
        }
    }

    private struct StoppedService: Decodable { let pid, port: Int }
    private struct Inventory: Decodable {
        let tasks: [AgentTask]
        let totalSize: Int
    }
    private struct AgentTask: Decodable, Equatable {
        struct Status: Decodable, Equatable { let state, timestamp: String }
        struct Artifact: Decodable, Equatable {
            struct Part: Decodable, Equatable { let text: String }
            let artifactId: UUID
            let name: String
            let parts: [Part]
        }
        let id, contextId: UUID
        let status: Status
        let artifacts: [Artifact]
    }
}
