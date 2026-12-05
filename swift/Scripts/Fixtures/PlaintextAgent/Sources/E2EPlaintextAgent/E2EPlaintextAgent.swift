import Foundation
import GRPCCore
import GRPCNIOTransportHTTP2
import GRPCProtobuf

/// Registers just the product method that a read-only device info request needs.
private struct VersionService: RegistrableRPCService {
    func registerMethods<Transport: ServerTransport>(with router: inout RPCRouter<Transport>) {
        typealias Version = Wendy_Agent_Services_V1_WendyAgentService.Method.GetAgentVersion
        router.registerHandler(
            forMethod: Version.descriptor,
            deserializer: ProtobufDeserializer<Version.Input>(),
            serializer: ProtobufSerializer<Version.Output>()
        ) { request, _ in
            _ = try await ServerRequest(stream: request)
            var reply = Version.Output()
            reply.version = "test-plaintext"
            reply.os = "linux"
            return StreamingServerResponse(single: ServerResponse(message: reply))
        }
    }
}

@main
private struct E2EPlaintextAgent {
    enum Failure: Error { case expectedOptionalSocketPath, occupiedSocketPath, missingListener }

    static func main() async {
        do {
            try await serve()
        } catch {
            FileHandle.standardError.write(Data("Plaintext test endpoint failed: \(error)\n".utf8))
            exit(1)
        }
    }

    private static func serve() async throws {
        let arguments = CommandLine.arguments.dropFirst()
        guard arguments.count <= 1 else { throw Failure.expectedOptionalSocketPath }
        if let path = arguments.first {
            // NIO normally unlinks an existing socket before binding. This fixture
            // expects an unused name in the caller's private directory.
            let socket = URL(fileURLWithPath: path)
            let entries = try FileManager.default.contentsOfDirectory(
                atPath: socket.deletingLastPathComponent().path
            )
            guard !entries.contains(socket.lastPathComponent) else {
                throw Failure.occupiedSocketPath
            }
        }
        let transport = HTTP2ServerTransport.Posix(
            address: arguments.first.map { .unixDomainSocket(path: $0) }
                ?? .ipv4(host: "127.0.0.1", port: 0),
            transportSecurity: .plaintext
        )
        let server = GRPCServer(transport: transport, services: [VersionService()])
        async let serving: Void = server.serve()
        guard let address = try await server.listeningAddress else { throw Failure.missingListener }
        let endpoint: String
        if let ip = address.ipv4 {
            endpoint = "\(ip.host):\(ip.port)"
        } else if let socket = address.unixDomainSocket {
            endpoint = socket.path
        } else {
            throw Failure.missingListener
        }
        try FileHandle.standardOutput.write(contentsOf: Data((endpoint + "\n").utf8))
        try await serving
    }
}
