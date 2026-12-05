import Foundation
import Testing
import WendyE2ETesting

actor NetworkAppFixture {
    static let enabled = ProcessInfo.processInfo.environment["WENDY_E2E_NETWORK_APP"] == "true"
    private static let observer = URL(fileURLWithPath: #filePath)
        .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        .deletingLastPathComponent().deletingLastPathComponent()
        .appendingPathComponent(".github/ci-tests/http-app-loop/network_runtime.py").path
    static let command =
        "env WENDY_RUN_NO_CLOUD_FALLBACK=1 wendy --json --device 127.0.0.1:50051"
    private let project = "network-" + UUID().uuidString.lowercased()
    var host: String { project + "-host-web" }
    var app: String { isolated ? project : project + "-web" }
    let isolated: Bool
    private var ownsProjects = false

    init(isolated: Bool) { self.isolated = isolated }

    func prepare(_ cli: WendyE2ESession, _ agent: WendyE2ESession) async throws {
        try #require(
            cli.machine.isLocal && agent.machine.isLocal && cli.machine.os == .linux
                && agent.machine.os == .linux
        )
        try #require(WendyE2EEnvironment.deviceAddress == "127.0.0.1:50051")
        try #require(WendyE2EEnvironment.isolation == .perTest && !WendyE2EEnvironment.parallel)
        try #require((ProcessInfo.processInfo.environment["WENDY_AGENT_SOCKET"] ?? "").isEmpty)
        let run = try #require(WendyE2EEnvironment.runDirectory)
        let bin = try #require(WendyE2EEnvironment.agentBinDirectory)
        _ = try await observeBefore(
            cli,
            runDirectory: run,
            binaryDirectory: bin,
            image: HTTPAppFixture.prebuiltImage
        )
        try #require(try await Self.inventory(cli).isEmpty)
        ownsProjects = true
        try await writeProject(cli, path: project + "-host", mode: "host", port: 18080)
        try await writeProject(cli, path: project, mode: isolated ? nil : "none", port: 8080)
    }

    private func writeProject(
        _ cli: WendyE2ESession,
        path: String,
        mode: String?,
        port: Int
    ) async throws {
        let startServer =
            mode == "none"
            ? """
            from socketserver import TCPServer
            class OfflineHTTPServer(HTTPServer):
                def server_bind(self):
                    TCPServer.server_bind(self)
                    self.server_name, self.server_port = self.server_address
            OfflineHTTPServer(('0.0.0.0', int(sys.argv[1])), Reply).serve_forever()
            """ : "HTTPServer(('', int(sys.argv[1])), Reply).serve_forever()"
        let server = """
            import os, sys, uuid
            from http.server import BaseHTTPRequestHandler, HTTPServer
            instance = str(uuid.uuid4())
            class Reply(BaseHTTPRequestHandler):
                count = 0
                def do_GET(self):
                    Reply.count += 1
                    body = self.path.removeprefix('/').encode('ascii')
                    self.send_response(200)
                    self.send_header('Content-Length', str(len(body)))
                    self.send_header('X-App', os.environ['WENDY_APP_ID'])
                    self.send_header('X-Instance', instance)
                    self.send_header('X-Requests', str(Reply.count))
                    self.send_header('X-Client', self.client_address[0])
                    self.end_headers()
                    self.wfile.write(body)
            \(startServer)
            """
        var web: [String: Any] = [
            "image": HTTPAppFixture.prebuiltImage,
            "command": ["python3", "-u", "-c", server, String(port)],
        ]
        var services: [String: Any]
        try await cli.sh("mkdir \(path)")
        if let mode {
            web["network_mode"] = mode
            services = ["web": web]
        } else {
            services = [
                "api": web,
                "worker": [
                    "image": HTTPAppFixture.prebuiltImage, "command": ["sleep", "infinity"],
                    "depends_on": ["api"],
                ],
            ]
            try await LocalCLIAssertions.write(
                cli,
                path: path + "/wendy.json",
                text: #"{"appId":"\#(path)","isolation":"isolated","platform":"linux"}"#
            )
        }
        let data = try JSONSerialization.data(
            withJSONObject: ["services": services],
            options: [.sortedKeys, .withoutEscapingSlashes]
        )
        try await LocalCLIAssertions.write(
            cli,
            path: path + "/compose.yml",
            text: String(decoding: data, as: UTF8.self)
        )
    }

    func deploy(_ cli: WendyE2ESession, peer: Bool = false) async throws {
        let path = peer ? project + "-host" : project
        try await cli.sh(
            "\(Self.command) run --prefix \(path) --skip-cloud-registration --detach --no-restart </dev/null"
        )
        let names = try await Self.inventory(cli)
        try #require(names.sorted() == (peer ? [host] : [host, app].sorted()))
    }

    static func inventory(_ cli: WendyE2ESession) async throws -> [String] {
        try await cli.sh("\(Self.command) device apps list") { result in
            try result.requireSuccess()
            return try JSONDecoder().decode(
                [HTTPAppFixture.App].self,
                from: Data(result.stdout.utf8)
            ).map(\.name)
        }
    }

    func stop(_ cli: WendyE2ESession) async throws {
        try await cli.sh("\(Self.command) device apps stop \(app)")
    }

    func start(_ cli: WendyE2ESession) async throws {
        try await cli.sh("\(Self.command) device apps start \(app) --detach")
    }

    func remove(_ cli: WendyE2ESession) async throws {
        try await cli.sh("\(Self.command) device apps remove \(app) --force")
        try #require(try await Self.inventory(cli) == [host])
    }

    private func observeBefore(
        _ cli: WendyE2ESession,
        runDirectory: String,
        binaryDirectory: String,
        image: String
    ) async throws -> Data {
        let args = ([Self.observer, "before", runDirectory, binaryDirectory, image])
            .map(LocalCLIAssertions.quote).joined(separator: " ")
        return try await cli.sh("python3 -BI " + args) { result in
            try result.requireSuccess()
            return Data(result.stdout.utf8)
        }
    }

    private func readTextIfPresent(_ path: String) throws -> String? {
        do { return try String(contentsOfFile: path, encoding: .utf8) } catch {
            let cocoa = error as NSError
            if cocoa.domain == NSCocoaErrorDomain
                && cocoa.code == CocoaError.fileReadNoSuchFile.rawValue
            {
                return nil
            }
            throw error
        }
    }

    struct Service: Decodable {
        let process: [UInt64]
        let ip, gateway: String
        let apiAliases: [String]?
    }

    func services(_ cli: WendyE2ESession) async throws -> [String: Service] {
        let pids = try await ManagedNetworkObservation.servicePIDs(
            cli,
            app: app,
            services: ["api", "worker"]
        )
        let apiPID = try #require(pids["api"], "missing api task PID")
        let workerPID = try #require(pids["worker"], "missing worker task PID")
        let api = try await ManagedNetworkObservation.serviceNetwork(
            cli,
            app: app,
            service: "api",
            pid: apiPID,
            bridgeInternet: false
        )
        let worker = try await ManagedNetworkObservation.serviceNetwork(
            cli,
            app: app,
            service: "worker",
            pid: workerPID,
            bridgeInternet: false
        )
        try #require(
            api.process != worker.process && api.netns != worker.netns
                && api.ip != worker.ip && api.ifindex != worker.ifindex
                && api.subnet == worker.subnet && api.bridge == worker.bridge
                && api.bridge == ManagedNetworkObservation.bridgeName(for: app)
        )
        try #require(
            try await ManagedNetworkObservation.command(cli, "ss", ["-H", "-lnt", "sport = :8080"])
                .isEmpty
        )

        let hostsPath = "/proc/\(worker.pid)/root/etc/hosts"
        let hosts = try readTextIfPresent(hostsPath) ?? ""
        let aliases: [String] = hosts.split(whereSeparator: \.isNewline).compactMap { line in
            let content = line.split(
                separator: "#",
                maxSplits: 1,
                omittingEmptySubsequences: false
            )[0]
            let fields = content.split(whereSeparator: \.isWhitespace)
            return fields.count > 1 && fields.dropFirst().contains("api") ? String(fields[0]) : nil
        }
        var workerRow = worker.row
        workerRow["apiAliases"] = aliases
        let receipt = try JSONSerialization.data(
            withJSONObject: ["api": api.row, "worker": workerRow],
            options: [.sortedKeys, .withoutEscapingSlashes]
        )
        try await LocalCLIAssertions.write(
            cli,
            path: app + "/network.json",
            text: String(decoding: receipt, as: UTF8.self)
        )
        return try JSONDecoder().decode([String: Service].self, from: receipt)
    }

    struct Reply: Decodable {
        let instance: UUID
        let requests: Int
        let resolved, client, body, app: String
    }

    func request(
        _ cli: WendyE2ESession,
        from container: String? = nil,
        to hostname: String,
        port: Int,
        owner: String
    ) async throws -> Reply {
        let nonce = UUID().uuidString
        let client = """
            import http.client, json, socket, time
            host = '\(hostname)'
            addr = socket.gethostbyname(host)
            for attempt in range(20):
                c = http.client.HTTPConnection(host, \(port), timeout=2)
                try:
                    c.connect()
                    break
                except ConnectionRefusedError:
                    if attempt == 19: raise
                    time.sleep(0.2)
            assert c.sock.getpeername()[0] == addr
            c.request('GET', '/\(nonce)')
            r = c.getresponse()
            assert r.status == 200
            print(json.dumps(dict(resolved=addr, body=r.read(128).decode(), client=r.headers['X-Client'],
                                  instance=r.headers['X-Instance'], requests=int(r.headers['X-Requests']), app=r.headers['X-App'])))
            """
        let text = try await python(cli, from: container, script: client)
        let reply = try JSONDecoder().decode(Reply.self, from: text)
        try #require(reply.body == nonce && reply.app == owner && reply.requests > 0)
        return reply
    }

    func requireRefused(
        _ cli: WendyE2ESession,
        from container: String? = nil,
        address: String = "127.0.0.1",
        port: Int
    ) async throws {
        let text = try await python(
            cli,
            from: container,
            script: """
                import errno, socket
                with socket.socket() as s:
                    s.settimeout(2)
                    result = s.connect_ex(('\(address)', \(port)))
                    if result != errno.ECONNREFUSED: raise RuntimeError(f'unexpected connect result {result}')
                    print('ECONNREFUSED')
                """
        )
        try #require(
            String(decoding: text, as: UTF8.self).trimmingCharacters(in: .whitespacesAndNewlines)
                == "ECONNREFUSED"
        )
    }

    private func python(
        _ cli: WendyE2ESession,
        from container: String?,
        script: String
    ) async throws -> Data {
        let prefix = container.map { Self.command + " device attach " + $0 + " -- " } ?? ""
        return try await cli.sh(
            "timeout 20s " + prefix + "python3 -I -c " + LocalCLIAssertions.quote(script)
                + " </dev/null"
        ) { result in
            try result.requireSuccess()
            return Data(result.stdout.utf8)
        }
    }

    func cleanup(_ cli: WendyE2ESession) async throws {
        guard ownsProjects else { return }
        // A partial deploy may have created one sibling. Try each project's
        // removal even when the earlier removal or verification failed.
        for peer in [false, true] {
            do {
                if try await Self.inventory(cli).contains(peer ? host : app) {
                    try await cli.sh(
                        "\(Self.command) device apps remove \(peer ? host : app) --force"
                    )
                }
            } catch { Issue.record("Could not remove \(peer ? host : app): \(error)") }
        }
        if isolated {
            do { try await NetworkAppRuntime.verifyRetired(cli, app: app, removed: true) } catch {
                Issue.record("Residual network state for \(app): \(error)")
            }
        }
        try await NetworkAppRuntime.verifyEmpty(cli)
        try #require(try await Self.inventory(cli).isEmpty)
    }
}
