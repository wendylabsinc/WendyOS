import Foundation
import Testing

/// Controlled observations, not live CLI/Agent, network or hardware evidence.
@Suite
struct AuthModesObservationTests {
    private func diagnostic(_ json: String) throws -> AuthModesReadiness.Diagnostic {
        try JSONDecoder().decode(AuthModesReadiness.Diagnostic.self, from: Data(json.utf8))
    }

    @Test
    func `readiness retries only the original transient transport diagnostics`() throws {
        for json in [
            #"{"code":"device_unreachable","retryable":true,"message":"error reading from server: EOF"}"#,
            #"{"code":"grpc_unavailable","message":"connection refused"}"#,
        ] {
            #expect(try AuthModesReadiness.isTransientTransport(diagnostic(json)))
        }
        for json in [
            #"{"code":"device_unreachable","retryable":false,"message":"EOF"}"#,
            #"{"code":"device_auth_required","retryable":true,"message":"does not trust this computer's key"}"#,
            #"{"code":"device_unreachable","retryable":true,"message":"certificate identity mismatch"}"#,
            #"{"code":"grpc_permission_denied","message":"permission denied"}"#,
            #"{"code":"tool_not_found","message":"missing binary"}"#,
            #"{"code":"grpc_unavailable","message":"application not ready"}"#,
        ] {
            #expect(try !AuthModesReadiness.isTransientTransport(diagnostic(json)))
        }
    }

    @Test
    func `expected key refusal never becomes a transport retry`() throws {
        let refusal = try diagnostic(
            #"{"code":"device_auth_required","message":"device is Closed and does not trust this computer's key (sha256:fixture)"}"#
        )
        #expect(AuthModesReadiness.isExpectedKeyRefusal(refusal))
        #expect(!AuthModesReadiness.isTransientTransport(refusal))
        #expect(
            try !AuthModesReadiness.isExpectedKeyRefusal(
                diagnostic(#"{"code":"device_unreachable","message":"EOF"}"#)
            )
        )
    }

    @Test
    func `readiness reads the actual last envelope and refuses missing diagnostics`() throws {
        let body = try AuthModesReadiness.diagnostic(
            in: "notice\n"
                + #"{"error":{"code":"device_unreachable","retryable":true,"message":"EOF"}}"#
                + "\n"
        )
        #expect(AuthModesReadiness.isTransientTransport(body))
        #expect(throws: AuthModesReadiness.Failure.self) {
            try AuthModesReadiness.diagnostic(in: "generic failed command")
        }
        #expect(throws: (any Error).self) {
            try AuthModesReadiness.diagnostic(
                in: #"{"error":{"code":"device_unreachable","retryable":"true"}}"#
            )
        }
    }

    @Test
    func `readiness accepts an inventory or the explicitly selected refusal`() throws {
        #expect(
            try AuthModesReadiness.classify(exit: 0, stdout: "[]", stderr: "", allowed: true)
                == .allowed
        )
        let refusal =
            #"{"error":{"code":"device_auth_required","message":"does not trust this computer's key"}}"#
        #expect(
            try AuthModesReadiness.classify(exit: 3, stdout: "", stderr: refusal, allowed: false)
                == .denied
        )
        #expect(throws: AuthModesReadiness.Failure.self) {
            try AuthModesReadiness.classify(exit: 3, stdout: "", stderr: refusal, allowed: true)
        }
        #expect(throws: AuthModesReadiness.Failure.self) {
            try AuthModesReadiness.classify(exit: 0, stdout: "{}", stderr: "", allowed: true)
        }
    }

    @Test
    func `readiness rejects trailing commas in inventory and diagnostic JSON`() throws {
        #expect(throws: (any Error).self) {
            try AuthModesReadiness.classify(exit: 0, stdout: "[ {}, ]", stderr: "", allowed: true)
        }
        #expect(throws: AuthModesReadiness.Failure.self) {
            try AuthModesReadiness.classify(
                exit: 5,
                stdout: "",
                stderr:
                    #"{"error":{"code":"device_unreachable","retryable":true,"message":"EOF",}}"#,
                allowed: true
            )
        }
        #expect(
            try AuthModesReadiness.classify(
                exit: 0,
                stdout: #"[{"literal":",]","escaped":"\"}"}]"#,
                stderr: "",
                allowed: true
            ) == .allowed
        )
    }

    @Test(arguments: [false, true])
    func `readiness requires two expected reads after six seconds`(allowed: Bool) {
        var barrier = AuthModesReadiness.Barrier(allowed: allowed)
        let expected: AuthModesReadiness.Decision = allowed ? .allowed : .denied
        let observations = [
            (expected, Duration.seconds(5)), (expected, .seconds(6)),
            (.transportRetry, .seconds(7)), (expected, .seconds(8)),
            (expected, .seconds(9)), (allowed ? .denied : .allowed, .seconds(10)),
        ].map { barrier.observe($0.0, elapsed: $0.1) }
        #expect(observations == [false, false, false, false, true, false])
    }

    @Test(arguments: AuthModesDiscovery.Shape.allCases)
    func `TXT accepts only the expected resolved host and shape`(
        shape: AuthModesDiscovery.Shape
    ) throws {
        let output =
            "service can be reached at dedicated-board.local.:50051\n access=\(shape.rawValue) tls=true"
        #expect(
            try AuthModesDiscovery.txt(output, host: "dedicated-board.local", shape: shape)
                == .init(resolvedHost: "dedicated-board.local", access: shape)
        )
        #expect(try AuthModesDiscovery.txt(output, host: "other-board.local", shape: shape) == nil)
        #expect(
            try AuthModesDiscovery.txt(
                output,
                host: "dedicated-board.local",
                shape: shape == .open ? .closed : .open
            ) == nil
        )
    }

    @Test
    func `TXT refuses missing or conflicting record data`() throws {
        for output in [
            "access=closed",
            "can be reached at dedicated-board.local.:50051",
            "can be reached at dedicated-board.local.:50051 access=open access=closed",
            "can be reached at dedicated-board.local.unrelated.invalid.:50051 access=closed",
            "can be reached at .dedicated-board.local.:50051 access=closed",
            "can be reached at dedicated-board.local.:50051 other-access=closed",
            "can be reached at dedicated-board.local.:50051 access=closed-extra",
            "can be reached at dedicated-board.local.:50051 access=closed access=unrecognized",
        ] {
            #expect(
                try AuthModesDiscovery.txt(output, host: "dedicated-board.local", shape: .closed)
                    == nil
            )
        }
    }

    @Test
    func `TXT observer requires an explicit selected instance and local hostname`() throws {
        let target = try AuthModesDiscovery.Target(
            instance: "AuthModes-fixture",
            host: "dedicated-board.local",
            shape: .closed
        )
        #expect(target.instance == "AuthModes-fixture")
        for (instance, host) in [
            ("", "board.local"), ("service\n", "board.local"), ("service", ""),
            ("service", "board.example"),
        ] {
            #expect(throws: AuthModesDiscovery.Failure.self) {
                try AuthModesDiscovery.Target(instance: instance, host: host, shape: .closed)
            }
        }
    }

    @Test(arguments: ["\r", "\n", "\r\n", "\0"])
    func `TXT target refuses each control sequence in instance and host`(control: String) {
        #expect(throws: AuthModesDiscovery.Failure.self) {
            try AuthModesDiscovery.Target(
                instance: "fixture" + control,
                host: "board.local",
                shape: .closed
            )
        }
        #expect(throws: AuthModesDiscovery.Failure.self) {
            try AuthModesDiscovery.Target(
                instance: "fixture",
                host: "board" + control + ".local",
                shape: .closed
            )
        }
    }

    @Test
    func `TXT resolution binds service interface host and TXT to one answer`() throws {
        let target = try AuthModesDiscovery.Target(
            instance: "AuthModes-fixture",
            host: "dedicated-board.local",
            shape: .closed
        )
        let answer =
            "12:01:02.003 AuthModes-fixture._wendyos._udp.local. can be reached at dedicated-board.local.:50051 (interface 5)\n access=closed tls=false\n"
        #expect(
            try AuthModesDiscovery.resolvedTXT(
                "Lookup AuthModes-fixture._wendyos._udp.local.\n" + answer,
                target: target,
                interfaceIndex: 5
            )
                == .init(resolvedHost: "dedicated-board.local", access: .closed)
        )
        for output in [
            answer + answer,
            answer.replacingOccurrences(
                of: "AuthModes-fixture._wendyos",
                with: "Unrelated._wendyos"
            ),
            answer.replacingOccurrences(of: "interface 5", with: "interface 6"),
            "access=closed\n" + answer.replacingOccurrences(of: "access=closed ", with: ""),
            answer + "unrelated response row\n",
        ] {
            #expect(throws: AuthModesDiscovery.Failure.self) {
                try AuthModesDiscovery.resolvedTXT(output, target: target, interfaceIndex: 5)
            }
        }
        #expect(
            try AuthModesDiscovery.resolvedTXT(
                answer.replacingOccurrences(of: "access=closed", with: "access=open"),
                target: target,
                interfaceIndex: 5
            ) == nil
        )
    }

    @Test
    func `discovery known and correct displays remain distinct`() throws {
        let known = "○ AuthModes-fixture 192.0.2.1\n● provisioned  ○ unprovisioned\n"
        let correct =
            "◐ AuthModes-fixture 192.0.2.1\n● provisioned  ○ unprovisioned  ◐ closed (trusted keys only)\n"
        #expect(
            try AuthModesDiscovery.closedDisplay(
                known,
                service: "AuthModes-fixture",
                address: "192.0.2.1"
            ) == .missingClosedMarker
        )
        #expect(
            try AuthModesDiscovery.closedDisplay(
                correct,
                service: "AuthModes-fixture",
                address: "192.0.2.1"
            ) == .closed
        )
    }

    @Test
    func `discovery mixed missing and unrelated displays remain ordinary errors`() {
        let known = "○ AuthModes-fixture 192.0.2.1\n● provisioned  ○ unprovisioned\n"
        for table in [
            known + "warning: unrelated failure\n",
            known + "AuthModes-fixture 192.0.2.1\n",
            known.replacingOccurrences(of: "○ AuthModes", with: "○ ◐ AuthModes"),
            known + "◐ closed (trusted keys only)\n",
            known.replacingOccurrences(of: "192.0.2.1", with: "192.0.2.2"),
            known.replacingOccurrences(of: "192.0.2.1", with: "192.0.2.10"),
            known.replacingOccurrences(of: "AuthModes-fixture", with: "AuthModes-fixture-other"),
            known.replacingOccurrences(
                of: "○ unprovisioned",
                with: "○ unprovisioned ! not using mTLS"
            ),
        ] {
            #expect(throws: AuthModesDiscovery.Failure.self) {
                try AuthModesDiscovery.closedDisplay(
                    table,
                    service: "AuthModes-fixture",
                    address: "192.0.2.1"
                )
            }
        }
    }
}
