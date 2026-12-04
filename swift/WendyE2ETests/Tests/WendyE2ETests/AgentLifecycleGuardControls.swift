import Foundation
import Testing
import WendyE2ETesting

#if os(Linux)
    import Glibc
#endif

struct AgentLifecycleGuardControls {
    @Test func namespaceIdentityMustBeTypedAndPrivate() {
        for kind in ["pid", "mnt", "net", "uts"] {
            let actual = "\(kind):[12]"
            #expect(AgentLifecycleFixture.privateNamespace(kind, current: actual, outer: "\(kind):[11]"))
            for invalid in [actual, "", "pid:12", "other:[11]", "\(kind):[0]", "\(kind):[11]\n"] {
                #expect(!AgentLifecycleFixture.privateNamespace(kind, current: actual, outer: invalid))
                #expect(!AgentLifecycleFixture.privateNamespace(kind, current: invalid, outer: actual))
            }
        }
    }

    #if os(Linux)
        @Test(.enabled(if: ProcessInfo.processInfo.environment["WENDY_E2E_AGENT_LIFECYCLE"] == "true"))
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
                        $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { bind(fd, $0, length) }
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
