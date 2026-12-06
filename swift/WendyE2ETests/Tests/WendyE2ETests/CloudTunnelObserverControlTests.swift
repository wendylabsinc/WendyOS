#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting

    @Suite
    struct `Cloud tunnel observer controls` {
        @Test
        func `requires the selected loopback port to be closed and reusable`() throws {
            let reservation = try WendyE2ETCPConnectionObserver()
            let port = try #require(Int(reservation.endpoint.split(separator: ":").last ?? ""))
            reservation.close()

            try CloudTunnelObserver.requireClosedAndReusable(port: port)
        }

        @Test
        func `accepts the exact fresh reply and increasing request count`() throws {
            let app = "e2e-6cccd9e5-ae1d-4c61-8bb6-3aab33621b0c"
            let instance = "6cccd9e5-ae1d-4c61-8bb6-3aab33621b0d"
            let nonce = "6cccd9e5-ae1d-4c61-8bb6-3aab33621b0e"
            let data = Data(
                """
                {"app":"\(app)","instance":"\(instance)","version":"1.0.0","requests":8,"nonce":"\(nonce)","source":"http-app-loop/challenge-v1"}
                """.utf8
            )

            #expect(
                try CloudTunnelObserver.requestCount(
                    data,
                    status: 200,
                    app: app,
                    instance: instance,
                    nonce: nonce,
                    minimumRequests: 7
                ) == 8
            )
        }

        @Test
        func `rejects altered identity protocol stale counters and malformed status`() {
            let app = "e2e-6cccd9e5-ae1d-4c61-8bb6-3aab33621b0c"
            let instance = "6cccd9e5-ae1d-4c61-8bb6-3aab33621b0d"
            let nonce = "6cccd9e5-ae1d-4c61-8bb6-3aab33621b0e"
            let reply = """
                {"app":"\(app)","instance":"\(instance)","version":"1.0.0","requests":8,"nonce":"\(nonce)","source":"http-app-loop/challenge-v1"}
                """
            let cases: [(String, Int, Int)] = [
                (reply, 503, 7),
                (reply.replacingOccurrences(of: app, with: "e2e-other"), 200, 7),
                (reply.replacingOccurrences(of: instance, with: "other-instance"), 200, 7),
                (reply.replacingOccurrences(of: nonce, with: "old-nonce"), 200, 7),
                (
                    reply.replacingOccurrences(
                        of: "\"version\":\"1.0.0\"",
                        with: "\"version\":\"2.0.0\""
                    ), 200, 7
                ),
                (reply.replacingOccurrences(of: "\"requests\":8", with: "\"requests\":7"), 200, 7),
                (
                    reply.replacingOccurrences(of: "\"requests\":8", with: "\"requests\":true"),
                    200, 7
                ),
                (reply.replacingOccurrences(of: "}", with: ",\"extra\":true}"), 200, 7),
            ]

            for (text, status, minimum) in cases {
                #expect(throws: (any Error).self) {
                    try CloudTunnelObserver.requestCount(
                        Data(text.utf8),
                        status: status,
                        app: app,
                        instance: instance,
                        nonce: nonce,
                        minimumRequests: minimum
                    )
                }
            }
        }
    }
#endif
