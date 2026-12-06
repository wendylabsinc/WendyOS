import Foundation
import WendyE2ETesting

enum DoctorPhase: String, CaseIterable {
    case healthy, manifest, endpoint, docker, deadline, recovered, human

    var exit: Int {
        switch self {
        case .manifest, .endpoint, .docker, .deadline: 1
        default: 0
        }
    }

    func check(_ text: String, version: String, arch: String, privateValues: [String]) throws {
        if self == .human {
            let lines = text.components(separatedBy: .newlines)
            guard lines.first == "Wendy setup", let start = lines.firstIndex(of: "Ready"),
                lines.contains("No blocking issues found in the checks performed.")
            else { throw AppTerminalError("Missing healthy human summary") }
            var ready = [String]()
            for line in lines.dropFirst(start + 1) {
                let row = line.split(maxSplits: 1, whereSeparator: { $0.isWhitespace })
                if row.isEmpty { break }
                guard row.count == 2, row[0] == "OK" else {
                    throw AppTerminalError("Invalid Ready row")
                }
                ready.append(row[1].trimmingCharacters(in: .whitespaces))
            }
            for label in [
                "Project", "Docker CLI", "Docker engine", "Docker Buildx", "Selected device",
                "Device connection", "Wendy Agent",
            ] {
                guard ready.filter({ $0 == label }).count == 1 else {
                    throw AppTerminalError("Missing or repeated Ready label: \(label)")
                }
            }
            return
        }

        let bytes = Data(text.utf8)
        let object = try WendyFixtureJSON.object(bytes)
        let decoded = try JSONSerialization.data(
            withJSONObject: object,
            options: [.withoutEscapingSlashes]
        )
        guard !privateValues.contains(where: String(decoding: decoded, as: UTF8.self).contains)
        else { throw AppTerminalError("Encoded private fixture detail in doctor report") }
        guard let schema = object["schema_version"] as? NSNumber,
            !["d", "f"].contains(String(cString: schema.objCType)),
            schema == 1,
            let typedSchema = try? JSONDecoder().decode(Schema.self, from: bytes),
            typedSchema.schema_version == 1
        else { throw AppTerminalError("Unexpected doctor schema") }
        let report = try JSONDecoder().decode(Report.self, from: bytes)
        guard report.cli_version == version, report.os == "linux", report.arch == arch
        else { throw AppTerminalError("Incorrect CLI identity in doctor report") }
        var rows: [String: Row] = [:]
        for row in report.checks {
            guard rows.updateValue(row, forKey: row.id) == nil,
                ["pass", "fail", "unknown", "not_required"].contains(row.status),
                !row.code.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty,
                !row.message.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
            else { throw AppTerminalError("Duplicate or invalid doctor check") }
            if row.status == "fail",
                (row.remediation ?? "").trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
            {
                throw AppTerminalError("Failed check lacks remediation")
            }
        }
        let failed = Set(report.checks.filter { $0.required && $0.status == "fail" }.map(\.id))
        guard report.ok == failed.isEmpty else {
            throw AppTerminalError("Inconsistent doctor summary")
        }
        if self == .deadline {
            guard failed.contains("diagnostics"), rows["diagnostics"]?.code == "diagnostic_timeout"
            else { throw AppTerminalError("Missing diagnostic timeout") }
            return
        }

        var expected: [String: (String, Bool, String)] = [
            "cli_config": ("pass", false, "config_readable"),
            "project": ("pass", true, "project_valid"),
            "docker_executable": ("pass", true, "docker_executable_available"),
            "docker_daemon": ("pass", true, "docker_daemon_available"),
            "docker_buildx": ("pass", true, "docker_buildx_available"),
            "selected_target": ("pass", true, "target_selected"),
            "device_reachable": ("pass", true, "endpoint_reachable"),
            "wendy_agent": ("pass", false, "agent_responding"),
            "authentication": ("not_required", false, "local_unprovisioned"),
        ]
        switch self {
        case .manifest: expected["project"] = ("fail", true, "project_invalid")
        case .docker: expected["docker_daemon"] = ("fail", true, "docker_daemon_unavailable")
        case .endpoint:
            expected["device_reachable"] = ("fail", true, "target_unreachable")
            expected["wendy_agent"] = ("unknown", false, "agent_unverified")
            expected["authentication"] = ("unknown", false, "auth_not_validated")
        default: break
        }
        for (id, value) in expected {
            guard let row = rows[id], (row.status, row.required, row.code) == value
            else { throw AppTerminalError("Unexpected doctor result for \(id)") }
        }
        guard failed == Set(expected.filter { $0.value.0 == "fail" && $0.value.1 }.keys)
        else { throw AppTerminalError("Unexpected blocking check") }
        for id in ["qemu_executable", "qemu_firmware"] {
            guard let row = rows[id], !row.required, ["pass", "fail"].contains(row.status)
            else { throw AppTerminalError("Invalid optional check for \(id)") }
        }
    }

    private struct Schema: Decodable {
        let schema_version: Int
    }

    private struct Report: Decodable {
        let cli_version, os, arch: String
        let ok: Bool
        let checks: [Row]
    }

    private struct Row: Decodable {
        let id, status, code, message: String
        let required: Bool
        let remediation: String?
    }
}
