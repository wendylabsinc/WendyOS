import Foundation
import Testing
import WendyE2ETesting

#if os(Linux)
    import Glibc
#endif

struct AgentLifecycleGuardControls {
    @Test func decodesTheAgentIdentityFromItsGRPCFrame() throws {
        func varint(_ value: UInt64) -> [UInt8] {
            var value = value
            var bytes: [UInt8] = []
            while value >= 0x80 {
                bytes.append(UInt8(value & 0x7f) | 0x80)
                value >>= 7
            }
            bytes.append(UInt8(value))
            return bytes
        }

        func stringField(_ number: UInt64, _ value: String) -> [UInt8] {
            let bytes = Array(value.utf8)
            return varint(number << 3 | 2) + varint(UInt64(bytes.count)) + bytes
        }

        let payload =
            stringField(1, "dev")
            + stringField(3, "ubuntu")
            + stringField(4, "arm64")
            + stringField(20, String(repeating: "a", count: 64))
            + stringField(21, "wendy-e2e-lifecycle")
            + varint(18 << 3) + varint(8_589_934_592)
        let frame = Data(
            [
                0, UInt8(payload.count >> 24), UInt8(payload.count >> 16),
                UInt8(payload.count >> 8), UInt8(payload.count),
            ] + payload
        )

        #expect(
            try AgentLifecycleIdentity(grpcFrame: frame)
                == AgentLifecycleIdentity(
                    version: "dev",
                    os: "ubuntu",
                    cpuArchitecture: "arm64",
                    binarySha256: String(repeating: "a", count: 64),
                    hostname: "wendy-e2e-lifecycle"
                )
        )
    }

    @Test func rejectsInvalidAgentIdentityFrames() {
        #expect(throws: AgentLifecycleIdentityError.invalidFrame) {
            try AgentLifecycleIdentity(grpcFrame: Data([1, 0, 0, 0, 0]))
        }
        #expect(throws: AgentLifecycleIdentityError.invalidFrame) {
            try AgentLifecycleIdentity(grpcFrame: Data([0, 0, 0, 0, 2, 0]))
        }
        #expect(throws: AgentLifecycleIdentityError.invalidMessage) {
            try AgentLifecycleIdentity(grpcFrame: Data([0, 0, 0, 0, 1, 0x0a]))
        }
    }

    @Test func namespaceIdentityMustBeTypedAndPrivate() {
        for kind in ["pid", "mnt", "net", "uts"] {
            let actual = "\(kind):[12]"
            #expect(
                AgentLifecycleFixture.privateNamespace(kind, current: actual, outer: "\(kind):[11]")
            )
            for invalid in [actual, "", "pid:12", "other:[11]", "\(kind):[0]", "\(kind):[11]\n"] {
                #expect(
                    !AgentLifecycleFixture.privateNamespace(kind, current: actual, outer: invalid)
                )
                #expect(
                    !AgentLifecycleFixture.privateNamespace(kind, current: invalid, outer: actual)
                )
            }
        }
    }

    #if os(Linux)
        @Test(
            .enabled(if: ProcessInfo.processInfo.environment["WENDY_E2E_AGENT_LIFECYCLE"] == "true")
        )
        func rejectsAnOccupiedPrimaryOrSecondaryListener() async throws {
            let fixture = AgentLifecycleFixture()
            try await WendyE2ESession.with(.cli) { cli in
                try await fixture.requireIsolation(cli)
                for port in [50051, 50052] {
                    let fd = socket(AF_INET, Int32(SOCK_STREAM.rawValue), 0)
                    try #require(fd >= 0)
                    defer { _ = close(fd) }
                    var address = sockaddr_in()
                    address.sin_family = sa_family_t(AF_INET)
                    address.sin_port = UInt16(port).bigEndian
                    address.sin_addr.s_addr = inet_addr("127.0.0.1")
                    let length = socklen_t(MemoryLayout<sockaddr_in>.size)
                    let rc = withUnsafePointer(to: &address) {
                        $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                            bind(fd, $0, length)
                        }
                    }
                    try #require(rc == 0)
                    try #require(listen(fd, 1) == 0)
                    await #expect(throws: AgentLifecycleFixture.OccupiedEndpoint(port: port)) {
                        try await fixture.requireClosedEndpoints(cli)
                    }
                }
                try await fixture.requireClosedEndpoints(cli)
            }
        }
    #endif
}
