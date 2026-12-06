#if os(macOS) || os(Linux)
    import Foundation
    import WendyE2ETesting

    #if canImport(FoundationNetworking)
        import FoundationNetworking
    #endif

    #if os(macOS)
        import Darwin
    #elseif os(Linux)
        import Glibc
    #endif

    enum CloudTunnelObserver {
        private struct Reply: Decodable {
            let app: String
            let instance: String
            let version: String
            let requests: Int
            let nonce: String
            let source: String
        }

        private struct Streams {
            var stdout = [UInt8]()
            var stderr = [UInt8]()
        }

        enum Failure: Error, CustomStringConvertible {
            case invalidTarget
            case invalidReply(String)
            case unsupportedMachine
            case listenerDidNotStart
            case listenerOwnershipChanged
            case listenerDidNotClose
            case cliDidNotExitSuccessfully
            case outputLimitExceeded
            case cleanupFailed(primary: String, cleanup: String)

            var description: String {
                switch self {
                case .invalidTarget: "Invalid Cloud tunnel fixture target"
                case .invalidReply(let reason): "Invalid tunneled HTTP reply: \(reason)"
                case .unsupportedMachine:
                    "Cloud tunnel observer requires a local macOS or Linux session"
                case .listenerDidNotStart: "CLI did not own the loopback listener within 45 seconds"
                case .listenerOwnershipChanged: "CLI listener ownership changed while forwarding"
                case .listenerDidNotClose: "CLI listener remained open after interruption"
                case .cliDidNotExitSuccessfully: "CLI did not exit successfully after SIGINT"
                case .outputLimitExceeded: "CLI output exceeded the private 64 KiB capture limit"
                case .cleanupFailed(let primary, let cleanup):
                    "Tunnel observation failed: \(primary); process cleanup failed: \(cleanup)"
                }
            }
        }

        static func run(
            on session: WendyE2ESession,
            endpoint: String,
            tenant: String,
            asset: String,
            app: String,
            instance: String,
            remotePort: Int,
            minimumRequests: Int
        ) async throws {
            try validateTarget(
                endpoint: endpoint,
                tenant: tenant,
                asset: asset,
                app: app,
                instance: instance,
                remotePort: remotePort,
                minimumRequests: minimumRequests
            )
            guard session.machine.isLocal else {
                throw Failure.unsupportedMachine
            }

            for key in ["WENDY_AGENT_SOCKET", "WENDY_CLOUD_INSECURE", "WENDY_BROKER_URL"] {
                guard (session.env[key] ?? "").isEmpty else { throw Failure.invalidTarget }
            }
            let localPort = try selectUnusedLoopbackPort()

            let process = try await session.startProcess(
                executable: "wendy",
                arguments: [
                    "cloud", "tunnel", "\(localPort):\(remotePort)", "--cloud-grpc", endpoint,
                    "--device", asset, "--json",
                ],
                capture: .streaming,
                timeoutSeconds: 180,
                terminationGraceSeconds: 2,
                transcriptLimit: 64 * 1024,
                recording: .privateCommand
            )

            var streams = Streams()
            var primaryError: (any Error)?
            do {
                // The retired observer used subprocess.DEVNULL; preserve immediate EOF.
                try await process.closeStdin()
                streams = try await waitForListener(
                    process,
                    port: localPort,
                    session: session,
                    streams: streams
                )
                var requests = minimumRequests
                for _ in 0..<2 {
                    let nonce = UUID().uuidString.lowercased()
                    let count = try await challenge(
                        port: localPort,
                        app: app,
                        instance: instance,
                        nonce: nonce,
                        minimumRequests: requests
                    )
                    requests = count
                }
                guard try await ownsListener(session, pid: process.pid, port: localPort) else {
                    throw Failure.listenerOwnershipChanged
                }
            } catch {
                primaryError = error
            }

            do {
                try await process.interruptGroup(
                    deadline: ContinuousClock.now.advanced(by: .seconds(5))
                )
                let exit = try await process.wait(
                    deadline: ContinuousClock.now.advanced(by: .seconds(15))
                )
                streams = try await drain(process, into: streams)
                guard exit.isSuccess else { throw Failure.cliDidNotExitSuccessfully }
                try requireClosedAndReusable(port: localPort)
            } catch {
                if primaryError == nil { primaryError = error }
                do { try await process.cleanup() } catch let cleanupError {
                    primaryError = Failure.cleanupFailed(
                        primary: String(describing: primaryError ?? error),
                        cleanup: String(describing: cleanupError)
                    )
                }
                do { try requireClosedAndReusable(port: localPort) } catch let closeError {
                    primaryError = primaryError ?? closeError
                }
            }

            do { try await process.cleanup() } catch let cleanupError {
                primaryError = primaryError ?? cleanupError
            }

            let output = String(decoding: streams.stdout + streams.stderr, as: UTF8.self)
            let notice = "127.0.0.1:\(localPort)"
            if !output.contains("Forwarding ") || !output.contains(notice)
                || !output.contains("(via cloud)") || output.contains("Cloud tunnel failed:")
            {
                primaryError =
                    primaryError
                    ?? Failure.invalidReply("CLI did not report the expected forwarding notice")
            }
            if let primaryError { throw primaryError }
        }

        static func validateTarget(
            endpoint: String,
            tenant: String,
            asset: String,
            app: String,
            instance: String,
            remotePort: Int,
            minimumRequests: Int
        ) throws {
            guard endpoint == "api.dev.wendy.sh:443",
                tenant == "45daaa8d-c04a-44b7-929e-b70aa6c124b9",
                UUID(uuidString: tenant)?.uuidString.lowercased() == tenant,
                asset == "b704d85a-fbf9-4ed2-ac9a-484c8d74de8b",
                UUID(uuidString: asset)?.uuidString.lowercased() == asset,
                app.hasPrefix("e2e-"),
                UUID(uuidString: String(app.dropFirst(4)))?.uuidString.lowercased()
                    == String(app.dropFirst(4)),
                UUID(uuidString: instance)?.uuidString.lowercased() == instance,
                (1...65535).contains(remotePort), minimumRequests >= 0
            else { throw Failure.invalidTarget }
            for key in ["WENDY_AGENT_SOCKET", "WENDY_CLOUD_INSECURE", "WENDY_BROKER_URL"] {
                guard (ProcessInfo.processInfo.environment[key] ?? "").isEmpty else {
                    throw Failure.invalidTarget
                }
            }
        }

        static func selectUnusedLoopbackPort() throws -> Int {
            #if os(macOS)
                let descriptor = Darwin.socket(AF_INET, SOCK_STREAM, 0)
            #elseif os(Linux)
                let descriptor = Glibc.socket(AF_INET, Int32(SOCK_STREAM.rawValue), 0)
            #else
                throw Failure.unsupportedMachine
            #endif
            guard descriptor >= 0 else { throw socketError("socket") }
            defer { closeSocket(descriptor) }
            var address = sockaddr_in()
            address.sin_family = sa_family_t(AF_INET)
            address.sin_addr.s_addr = inet_addr("127.0.0.1")
            #if os(macOS)
                address.sin_len = UInt8(MemoryLayout<sockaddr_in>.size)
            #endif
            let size = socklen_t(MemoryLayout<sockaddr_in>.size)
            guard withSockAddr(&address, { bind(descriptor, $0, size) }) == 0 else {
                throw socketError("port reservation")
            }
            var length = size
            guard withSockAddr(&address, { getsockname(descriptor, $0, &length) }) == 0 else {
                throw socketError("selected port")
            }
            return Int(UInt16(bigEndian: address.sin_port))
        }

        static func requestCount(
            _ data: Data,
            status: Int,
            app: String,
            instance: String,
            nonce: String,
            minimumRequests: Int
        ) throws -> Int {
            guard status == 200 else { throw Failure.invalidReply("HTTP status was not 200") }
            guard data.count <= 4096 else {
                throw Failure.invalidReply("response exceeded 4096 bytes")
            }
            let object = try JSONSerialization.jsonObject(with: data)
            guard let fields = object as? [String: Any],
                Set(fields.keys)
                    == Set(["app", "instance", "version", "requests", "nonce", "source"])
            else { throw Failure.invalidReply("response fields did not match the contract") }
            let reply = try JSONDecoder().decode(Reply.self, from: data)
            guard reply.app == app else {
                throw Failure.invalidReply("reply belongs to another app")
            }
            guard reply.instance == instance else {
                throw Failure.invalidReply("reply belongs to another process")
            }
            guard reply.version == "1.0.0" else {
                throw Failure.invalidReply("wrong fixture version")
            }
            guard reply.nonce == nonce else {
                throw Failure.invalidReply("stale or unrelated challenge")
            }
            guard reply.source == "http-app-loop/challenge-v1" else {
                throw Failure.invalidReply("wrong fixture protocol")
            }
            guard reply.requests > minimumRequests else {
                throw Failure.invalidReply("request counter did not advance")
            }
            return reply.requests
        }

        private static func challenge(
            port: Int,
            app: String,
            instance: String,
            nonce: String,
            minimumRequests: Int
        ) async throws -> Int {
            let url = URL(string: "http://127.0.0.1:\(port)/challenge/\(nonce)")!
            var request = URLRequest(
                url: url,
                cachePolicy: .reloadIgnoringLocalCacheData,
                timeoutInterval: 30
            )
            request.httpMethod = "GET"
            request.setValue("no-store", forHTTPHeaderField: "Cache-Control")
            let configuration = URLSessionConfiguration.ephemeral
            configuration.requestCachePolicy = .reloadIgnoringLocalCacheData
            configuration.timeoutIntervalForRequest = 30
            configuration.timeoutIntervalForResource = 30
            configuration.connectionProxyDictionary = [:]
            let session = URLSession(configuration: configuration)
            defer { session.invalidateAndCancel() }
            let (data, response) = try await session.data(for: request)
            guard let response = response as? HTTPURLResponse, response.url == url else {
                throw Failure.invalidReply("response was not from the requested endpoint")
            }
            return try requestCount(
                data,
                status: response.statusCode,
                app: app,
                instance: instance,
                nonce: nonce,
                minimumRequests: minimumRequests
            )
        }

        private static func waitForListener(
            _ process: WendyE2ELiveProcess,
            port: Int,
            session: WendyE2ESession,
            streams: Streams
        ) async throws -> Streams {
            var captured = streams
            let deadline = ContinuousClock.now.advanced(by: .seconds(45))
            while ContinuousClock.now < deadline {
                captured = try await drain(process, into: captured)
                if try await ownsListener(session, pid: process.pid, port: port) { return captured }
                do {
                    _ = try await process.wait(
                        deadline: ContinuousClock.now.advanced(by: .milliseconds(5))
                    )
                    throw Failure.listenerDidNotStart
                } catch WendyE2ELiveProcessError.deadlineExceeded(_) {
                    // Still starting; the process supervisor owns the hard deadline.
                }
                try await Task.sleep(for: .milliseconds(100))
            }
            throw Failure.listenerDidNotStart
        }

        private static func drain(
            _ process: WendyE2ELiveProcess,
            into streams: Streams
        ) async throws -> Streams {
            var captured = streams
            captured.stdout += try await process.consumeReadyStdout()
            captured.stderr += try await process.consumeReadyStderr()
            guard captured.stdout.count + captured.stderr.count <= 64 * 1024 else {
                throw Failure.outputLimitExceeded
            }
            return captured
        }

        private static func ownsListener(
            _ session: WendyE2ESession,
            pid: Int32,
            port: Int
        ) async throws -> Bool {
            #if os(Linux)
                let table = try Data(contentsOf: URL(fileURLWithPath: "/proc/net/tcp"))
                let portText = String(port, radix: 16).uppercased()
                let target =
                    "0100007F:\(String(repeating: "0", count: max(0, 4 - portText.count)))\(portText)"
                var inodes = Set<String>()
                for line in String(decoding: table, as: UTF8.self).split(separator: "\n")
                    .dropFirst()
                {
                    let row = line.split(whereSeparator: \.isWhitespace)
                    if row.count > 9, row[1] == target, row[3] == "0A" {
                        inodes.insert(String(row[9]))
                    }
                }
                guard inodes.count == 1 else { return false }
                let descriptors = URL(fileURLWithPath: "/proc/\(pid)/fd")
                let entries = try FileManager.default.contentsOfDirectory(atPath: descriptors.path)
                var sockets = Set<String>()
                for entry in entries {
                    let path = descriptors.appendingPathComponent(entry).path
                    do {
                        sockets.insert(
                            try FileManager.default.destinationOfSymbolicLink(atPath: path)
                        )
                    } catch let error as CocoaError where error.code == .fileReadNoSuchFile {
                        continue
                    }
                }
                return sockets.contains("socket:[\(inodes.first!)]")
            #elseif os(macOS)
                let result = try await session.run(
                    executable: "/usr/sbin/lsof",
                    arguments: [
                        "-a", "-p", String(pid), "-nP", "-iTCP:\(port)", "-sTCP:LISTEN", "-Fn",
                    ],
                    timeoutSeconds: 5,
                    recording: .privateCommand
                )
                let listener = "n127.0.0.1:\(port)"
                return result.status.isSuccess
                    && result.stdout.split(whereSeparator: \.isNewline).filter { $0 == listener }
                        .count
                        == 1
            #else
                throw Failure.unsupportedMachine
            #endif
        }

        static func requireClosedAndReusable(port: Int) throws {
            guard let port = UInt16(exactly: port) else { throw Failure.listenerDidNotClose }
            let control = try WendyE2ETCPConnectionObserver(port: port)
            control.close()
        }

        private static func closeSocket(_ descriptor: Int32) {
            #if os(macOS)
                Darwin.close(descriptor)
            #elseif os(Linux)
                Glibc.close(descriptor)
            #endif
        }

        private static func withSockAddr<Result>(
            _ address: inout sockaddr_in,
            _ body: (UnsafeMutablePointer<sockaddr>) -> Result
        ) -> Result {
            withUnsafeMutablePointer(to: &address) { pointer in
                pointer.withMemoryRebound(to: sockaddr.self, capacity: 1, body)
            }
        }

        private static func socketError(_ operation: String) -> NSError {
            NSError(domain: "CloudTunnelObserver.\(operation)", code: Int(errno))
        }
    }
#endif
