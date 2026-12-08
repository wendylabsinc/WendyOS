import Foundation
import WendyE2ETesting

enum ServiceBuildRecovery {
    static let roles = ["api", "backend", "worker"]
    static let source = HTTPAppFixture.supportDirectory.appendingPathComponent("main.py")

    static func prepare(at project: URL, port: Int) throws {
        var services: [String: [String: Any]] = [:]
        for (index, role) in roles.enumerated() {
            let context = project.appendingPathComponent(role)
            try FileManager.default.createDirectory(at: context, withIntermediateDirectories: false)
            try FileManager.default.copyItem(
                at: source,
                to: context.appendingPathComponent("main.py")
            )
            let releaseFile = role + "-release.txt"
            if role != "backend" {
                try Data((role + "-" + project.lastPathComponent).utf8).write(
                    to: context.appendingPathComponent(releaseFile),
                    options: .withoutOverwriting
                )
            }
            let recipe = """
                FROM \(HTTPAppFixture.prebuiltImage)
                WORKDIR /app
                COPY main.py .
                COPY \(releaseFile) release
                CMD ["sh","-ec","export E2E_HTTP_VERSION=$(cat /app/release); exec python -u main.py"]

                """
            try Data(recipe.utf8).write(
                to: context.appendingPathComponent("Dockerfile"),
                options: .withoutOverwriting
            )
            services[role] = [
                "context": role, "env": ["E2E_HTTP_PORT": String(port + index)],
                "entitlements": [
                    ["type": "network", "mode": "host"], ["type": "http", "port": port + index],
                ],
            ]
        }
        services["worker"]?["dependsOn"] = ["backend"]
        let manifest: [String: Any] = [
            "appId": project.lastPathComponent, "version": "1.0.0", "platform": "linux",
            "services": services,
        ]
        try JSONSerialization.data(
            withJSONObject: manifest,
            options: [.sortedKeys, .withoutEscapingSlashes]
        )
        .write(to: project.appendingPathComponent("wendy.json"), options: .withoutOverwriting)
    }

    static func requireInventory(
        app: String,
        partial: Bool,
        containers: String,
        images: String
    ) throws {
        let names = Set(
            containers.split(separator: "\n").map(String.init).filter {
                $0 == app || $0.hasPrefix(app + "_")
            }
        )
        let running = partial ? ["api"] : roles
        let imageRefs = Set(images.split(separator: "\n").map(String.init))
        let built = roles.filter { imageRefs.contains("localhost:5000/\(app)-\($0):latest") }
        guard names == Set(running.map { app + "_" + $0 }),
            built == (partial ? ["api", "worker"] : roles)
        else {
            throw AppTerminalError(
                "Unexpected deployment membership: containers \(names), built services \(built)"
            )
        }
    }

    static func requirePayload(app: String, role: String, root: URL) throws {
        guard
            try Data(contentsOf: root.appendingPathComponent("release"))
                == Data((role + "-" + app).utf8),
            try Data(contentsOf: root.appendingPathComponent("main.py")) == Data(contentsOf: source)
        else { throw AppTerminalError("Incorrect packaged service bytes for " + role) }
    }

    static func observe(_ cli: WendyE2ESession, app: String, port: Int, partial: Bool) async throws
    {
        let running = partial ? ["api"] : roles
        func ctr(_ args: [String]) async throws -> String {
            try await ComposeBuildArguments.output(cli, HTTPAppFixture.managedContainerd + args)
        }
        func tasks() async throws -> [String: Int] {
            try await HTTPAppFixture.managedServicePIDs(
                ctr(["tasks", "list"]),
                app: app,
                roles: Set(running)
            )
        }
        try await requireInventory(
            app: app,
            partial: partial,
            containers: ctr(["containers", "ls", "-q"]),
            images: ctr(["images", "ls", "-q"])
        )
        let before = try await tasks()
        let rows = try await ctr(["images", "ls"])
        var receipts: [String: ComposeBuildArguments.Process] = [:]
        for (index, role) in roles.enumerated() {
            let servicePort = port + index
            guard let pid = before[role] else {
                let listeners = try await ComposeBuildArguments.output(
                    cli,
                    ["ss", "-Hltn", "sport = :\(servicePort)"]
                )
                guard listeners.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else {
                    throw AppTerminalError("Unexpected listener for " + role)
                }
                continue
            }
            let info = try await ctr(["containers", "info", app + "_" + role])
            let record = try JSONDecoder().decode(
                ComposeBuildArguments.Info.self,
                from: Data(info.utf8)
            )
            let digest = try ComposeBuildArguments.image(
                info: record,
                rows: rows,
                app: app,
                role: role
            )
            receipts[role] = try await ComposeBuildArguments.process(
                cli,
                app: app,
                port: servicePort,
                pid: pid,
                version: role + "-" + app
            )
            try requirePayload(
                app: app,
                role: role,
                root: URL(fileURLWithPath: "/proc/\(pid)/root/app")
            )
            print("Observed \(role) image \(record.Image) \(digest)")
        }
        guard try await tasks() == before,
            try receipts.values.allSatisfy({ try HTTPAppFixture.taskStartTicks($0.pid) == $0.birth }
            )
        else { throw AppTerminalError("Service process changed during observation") }
        print(
            "Service recovery observations "
                + String(decoding: try JSONEncoder().encode(receipts), as: UTF8.self)
        )
    }
}
