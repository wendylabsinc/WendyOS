import Foundation
import Testing

/// Controlled observations, not live CLI/Agent, network or hardware evidence.
@Suite
struct AuthModesObservationTests {
    @Test
    func `keyless stream end uses only the terminal structured CLI diagnostic`() {
        let transport = #"{"error":{"code":"grpc_unavailable","message":"EOF","retryable":true}}"#
        #expect(AuthModesStreamRevocation.isExpectedKeylessEnd(transport + "\n"))
        #expect(
            AuthModesStreamRevocation.isExpectedKeylessEnd(
                "Log connection lost. Reconnecting...\n" + transport + "\n"
            )
        )
        for stderr in [
            "Log connection lost: unavailable\n",
            transport + "\nunrelated trailing failure\n",
            #"{"error":{"code":"internal_error","message":"EOF","retryable":false}}"#,
            "Log connection lost: EOF\n"
                + #"{"error":{"code":"file_not_found","message":"unavailable file","retryable":false}}"#,
            #"{"error":{"code":"grpc_unavailable","message":"context deadline exceeded","retryable":true}}"#,
            #"{"error":{"code":"grpc_unavailable","message":"EOF",}}"#,
            #"{"error":{"code":"grpc_unavailable"}}"#,
        ] { #expect(!AuthModesStreamRevocation.isExpectedKeylessEnd(stderr)) }
    }

    @Test
    func `terminal Enter requires the intended active row in a fresh frame`() {
        #expect(
            AuthModesTerminal.selected(
                " Linux Desktop\n> Headless Mac install",
                target: "Headless Mac"
            )
        )
        for text in [
            "Linux Desktop", "> Another device\n Linux Desktop", "> Linux DesktopExtra",
            ">\nLinux Desktop",
        ] {
            #expect(!AuthModesTerminal.selected(text, target: "Linux Desktop"))
        }
    }

    @Test
    func `connection notice is optional only for explicitly selected calls`() {
        let address = "127.0.0.1:50051"
        let notice =
            "127.0.0.1 is not enrolled: its identity was not verified against a saved device binding, and this connection is not encrypted.\n"
        for optedIn in [false, true] {
            #expect(
                AuthModesComputer.acceptsDiagnostic("", connectionNotice: optedIn, address: address)
            )
            #expect(
                AuthModesComputer.acceptsDiagnostic(
                    notice,
                    connectionNotice: optedIn,
                    address: address
                ) == optedIn
            )
            for unrelated in [
                notice + "\n", notice + "warning\n", "warning\n",
                notice.replacingOccurrences(of: "127.0.0.1", with: "127.0.0.2"),
            ] {
                #expect(
                    !AuthModesComputer.acceptsDiagnostic(
                        unrelated,
                        connectionNotice: optedIn,
                        address: address
                    )
                )
            }
        }
        let logNotice = "Requesting up to 100 recent log batches from the device.\n"
        #expect(
            AuthModesComputer.acceptsDiagnostic(logNotice, expected: logNotice, address: address)
        )
        #expect(!AuthModesComputer.acceptsDiagnostic("", expected: logNotice, address: address))
        #expect(!AuthModesComputer.acceptsDiagnostic(notice, expected: logNotice, address: address))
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

    /** Format from an owned macOS LocalOnly service; this is tooling evidence,
     not a live LAN/Agent discovery assertion. Fixture names are normalized. */
    @Test
    func `TXT recognizes actual resolver startup and escaped service presentation`() throws {
        let resolution = #"""
            Using LocalOnly
            Using interface -1
            Lookup Auth Modes fixture._authmode-qa._udp.local.
            DATE: ---Wed 02 Dec 2026---
            13:09:38.837  ...STARTING...
            13:09:38.837  Auth\032Modes\032fixture._authmode-qa._udp.local. can be reached at auth-modes-fixture.local.:9 (interface -1)
             access=closed tls=true
            """#.replacingOccurrences(of: "\n", with: "\r\n")
        let target = try AuthModesDiscovery.Target(
            instance: "Auth Modes fixture",
            host: "auth-modes-fixture.local",
            shape: .closed,
            serviceType: "_authmode-qa._udp"
        )
        #expect(
            try AuthModesDiscovery.resolvedTXT(
                resolution,
                target: target,
                interfaceIndex: UInt32.max
            )
                == .init(resolvedHost: "auth-modes-fixture.local", access: .closed)
        )
        #expect(throws: AuthModesDiscovery.Failure.self) {
            try AuthModesDiscovery.resolvedTXT(resolution, target: target, interfaceIndex: 5)
        }
        #expect(throws: AuthModesDiscovery.Failure.self) {
            try AuthModesDiscovery.resolvedTXT(
                resolution.replacingOccurrences(of: #"Auth\032Modes"#, with: #"Other\032Modes"#),
                target: target,
                interfaceIndex: UInt32.max
            )
        }
    }

    @Test
    func `discovery known and correct displays remain distinct`() throws {
        let known = "○ AuthModes-fixture 192.0.2.1\n● provisioned  ○ unprovisioned\n"
        let correct =
            "◐ AuthModes-fixture 192.0.2.1\n● provisioned  ○ unprovisioned  ◐ closed (trusted keys only)\n"
        #expect(
            try AuthModesDiscovery.deviceDisplay(
                known,
                service: "AuthModes-fixture",
                address: "192.0.2.1"
            ) == .unprovisioned
        )
        #expect(
            try AuthModesDiscovery.deviceDisplay(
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
                try AuthModesDiscovery.deviceDisplay(
                    table,
                    service: "AuthModes-fixture",
                    address: "192.0.2.1"
                )
            }
        }
    }
}
