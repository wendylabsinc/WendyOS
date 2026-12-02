import Foundation
import Testing
import WendyE2ETesting

/// Isolated admission/protocol observations for the approved Auth Modes cases.
/// See AuthModesCoverage.json for sub-assertions and hardware limits.
@Suite(
    .serialized,
    .enabled(if: authModesLocalTestsSupported, "Requires a local POSIX CLI and Go fixture runner")
)
struct `'Auth Modes isolated acceptance'` {
    @Test
    func `A01 accepts whole public output by file and stdin`() async throws {
        try await AuthModesFixture.isolated(
            "./internal/cli/commands",
            ["TestAuthModesA01PublicOutput"]
        )
    }

    @Test(.enabled(if: authModesUnprivilegedFileTestsSupported, "Root can read mode-000 files"))
    func `A01 preserves an unreadable local identity`() async throws {
        try await AuthModesFixture.isolated(
            "./internal/cli/commands",
            ["TestAuthModesA01UnreadableIdentity"]
        )
    }

    @Test
    func `A02 reports Open and refuses key management without creating access state`() async throws
    {
        try await AuthModesFixture.isolated("./internal/cli/commands", ["TestAuthModesA02Open"])
    }

    @Test
    func `A03 makes the closing computer its sole owner across fixture restart`() async throws {
        try await AuthModesFixture.isolated(
            "./internal/cli/commands",
            ["TestAuthModesA03FirstOwner"]
        )
    }

    @Test
    func `A04 requires nonterminal consent from each valid starting state`() async throws {
        try await AuthModesFixture.isolated(
            "./internal/cli/commands",
            ["TestAuthModesA04Consent", "TestAuthModesA04TerminalDecline"]
        )
    }

    @Test
    func `A05 refuses an untrusted key even with a stored Cloud certificate`() async throws {
        try await AuthModesFixture.isolated(
            "./internal/cli/commands",
            ["TestAuthModesA05Untrusted"]
        )
    }

    @Test
    func `A06 gives each trusted key its role and refuses nonowner key management`() async throws {
        try await AuthModesFixture.isolated("./internal/cli/commands", ["TestAuthModesA06Roles"])
    }

    @Test
    func `A07 changes a role by removing and adding the same public key`() async throws {
        try await AuthModesFixture.isolated(
            "./internal/cli/commands",
            ["TestAuthModesA07ChangeRole"]
        )
    }

    @Test
    func `A08 retains a usable owner after refusing removal of the last owner`() async throws {
        try await AuthModesFixture.isolated(
            "./internal/cli/commands",
            ["TestAuthModesA08LastOwner"]
        )
    }

    @Test
    func `A09 ends an actual stream when the isolated fixture honors restart`() async throws {
        try await AuthModesFixture.isolated(
            "./internal/agent/services",
            ["TestAuthModesA09RemovedStream"]
        )
    }

    @Test
    func `A10 refuses unsupported algorithms and malformed input without adding keys`() async throws
    {
        try await AuthModesFixture.isolated(
            "./internal/cli/commands",
            [
                "TestAuthModesA10Inputs", "TestDeviceKeysListEscapesLabels",
                "TestLocalKeyShowOutputIsAddableAsIs",
                "TestReadPublicKeyArgRefusesPrivateKeysAndJunk",
            ]
        )
    }

    @Test
    func `A11 admits every frozen method for exactly its assigned callers`() async throws {
        try await AuthModesFixture.isolated(
            "./internal/agent/interceptor",
            ["TestAuthModesA11FrozenMatrix"]
        )
    }

    @Test
    func `A14 reserves privileged method admission and root hooks for owners`() async throws {
        try await AuthModesFixture.isolated(
            "./internal/agent/interceptor",
            ["TestClosedAuthorizer"]
        )
    }

    @Test
    func `A15 checks deployment and exec privileges beyond method admission`() async throws {
        try await AuthModesFixture.isolated(
            "./internal/agent/containerd",
            [
                "TestDeployEntitlementsByCallerRole",
                "TestExecAndAttachNeedTheRoleTheAppsEntitlementsNeed",
            ]
        )
    }

    @Test
    func `A16 limits admin socket admission to operator authority`() async throws {
        try await AuthModesFixture.isolated(
            "./internal/agent/interceptor",
            ["TestAuthModesA11FrozenMatrix"]
        )
    }

    @Test
    func `A17 refuses nonowner forced recovery before the isolated scheduler`() async throws {
        try await AuthModesFixture.isolated(
            "./internal/agent/services",
            [
                "TestForcedRecoveryNeedsTheOwnerOnAClosedDevice",
                "TestRebootIntoForcedRecoveryReachesTheHost",
                "TestPlainRebootRequestIsANormalReboot",
            ]
        )
    }

    @Test
    func `A18 and A19 restore roles and keyless off across fixture restarts`() async throws {
        try await AuthModesFixture.isolated(
            "./internal/cli/commands",
            ["TestAuthModesA18A19Keyless", "TestRegistryOverLocalKey"]
        )
    }

    @Test
    func `A20 treats discovery shape as a display hint`() async throws {
        try await AuthModesFixture.isolated(
            "./internal/cli/commands",
            [
                "TestDiscoverShowsClosedShape", "TestDiscoverRowOfClosedDeviceReachedWithLocalKey",
                "TestLadderIgnoresLocalPinUnderAliases",
            ]
        )
    }

    @Test
    func `A21 retains identity pins and refuses a replacement device key`() async throws {
        try await AuthModesFixture.isolated(
            "./internal/cli/commands",
            ["TestLadderRefusesChangedLocalDeviceKey", "TestLadderIgnoresLocalPinUnderAliases"]
        )
    }

    @Test
    func `A22 preserves existing defensive no plaintext guarantees`() async throws {
        try await AuthModesFixture.isolated(
            "./internal/cli/commands",
            [
                "TestLadderNeverReachesLocallyPinnedDeviceInTheClear",
                "TestLadderNeverPlaintextAfterVerifiedLocalHandshake",
                "TestLadderNeverReadsCloseAfterVerifiedLocalHandshakeAsKeyRefused",
                "TestLadderRefusesCloudPinnedHostAnsweringAsLocalDevice",
                "TestLadderRefusesCloudPinnedHostRefusingLocalKey",
            ]
        )
    }

    @Test
    func `A23 reopens and creates a new sole owner without reviving keys`() async throws {
        try await AuthModesFixture.isolated("./internal/cli/commands", ["TestAuthModesA23Reopen"])
    }

    @Test
    func `A24 checks Closed ownership before public enrollment submits to Cloud`() async throws {
        try await AuthModesFixture.isolated(
            "./internal/cli/commands",
            ["TestAuthModesA24EnrollNormalEntry"]
        )
    }

    @Test
    func `A25 refuses access mutations while the isolated service is Enrolled`() async throws {
        try await AuthModesFixture.isolated(
            "./internal/agent/services",
            ["TestAccessShapeTransitions", "TestOpenAndEnrolledUnchanged"]
        )
    }

    @Test
    func `A26 preserves dormant Closed state through defensive cleanup`() async throws {
        try await AuthModesFixture.isolated(
            "./internal/agent/services",
            ["TestUnenrollKeepsClosedAccess"]
        )
    }

    @Test
    func `A28 verifies seed writing and protective first boot refusal paths`() async throws {
        try await AuthModesFixture.isolated(
            "./internal/cli/commands",
            [
                "TestAuthModesA28PublicCLIRefusals",
                "TestAuthModesA28DesktopRefusalBeforeReadiness", "TestAuthModesA28FailedFirstBoot",
                "TestAuthModesA28SeedWriteFailure",
                "TestInstallCloseSeedsThisComputerAsOwner",
                "TestInstallCloseRefusedWhereNoConfigPartitionIsWritten",
                "TestInstallCloseNeverLeavesTheDeviceOpenSilently",
                "TestInstallCloseSurfacesAPinMismatchAtOnce", "TestInstallCloseRefusesPreEnroll",
            ]
        )
    }

    @Test
    func `A28 refuses close on desktop routes before image lookup`() async throws {
        let artifacts = try WendyE2ERecorder(filePath: #filePath, function: #function, line: #line)
            .testDirectoryPath
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            let script = AuthModesFixture.root + "/.github/ci-tests/auth-modes/agent_journey.py"
            try await cli.sh(
                "python3 \(AuthModesFixture.quote(script)) --desktop-close-validation --artifacts \(AuthModesFixture.quote(artifacts)) --cli \"$(command -v wendy)\""
            ) { result in
                let records = try AuthModesKnownIssues.records(
                    commandSucceeded: result.status.isSuccess,
                    stdout: result.stdout,
                    stderr: result.stderr
                )
                let (routes, fingerprint) = try AuthModesKnownIssues.desktopResults(records)
                try AuthModesKnownIssues.desktopClose(routes, fingerprint: fingerprint)
            }
        }
    }

    /** The installer announces this computer's existing owner key before an
     unsupported storage choice is refused, without fetching a model or selecting a disk. */
    @Test
    func `A28 keeps the announced owner through a non-flash installer refusal`() async throws {
        let artifacts = try WendyE2ERecorder(
            filePath: #filePath,
            function: #function,
            line: #line
        ).testDirectoryPath
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            let script = AuthModesFixture.root + "/.github/ci-tests/auth-modes/agent_journey.py"
            try await cli.sh(
                "python3 \(AuthModesFixture.quote(script)) --installer-validation --artifacts \(AuthModesFixture.quote(artifacts)) --cli \"$(command -v wendy)\""
            ) { result in
                let records = try AuthModesKnownIssues.records(
                    commandSucceeded: result.status.isSuccess,
                    stdout: result.stdout,
                    stderr: result.stderr
                )
                struct Plan: Decodable {
                    let device_type: String
                    let method: String
                    let command: [String]?
                    let artifact_url: String?
                    let erase_scope: String
                    let requirements: [String]
                }
                let previews = records.filter { $0.command?.prefix(2) == ["install", "plan"] }
                try #require(previews.count == 2)
                for (record, model) in zip(previews, ["linux-desktop", "unitree-g1"]) {
                    try #require(record.exit == 0 && record.stderr == "")
                    #expect(record.command == ["install", "plan", "--device-type", model])
                    let plan = try JSONDecoder().decode(
                        Plan.self,
                        from: Data(#require(record.stdout).utf8)
                    )
                    #expect(plan.device_type == model)
                    #expect(plan.method == "agent")
                    #expect(plan.command?.isEmpty != false)
                    #expect(plan.artifact_url?.isEmpty != false)
                    #expect(plan.erase_scope.contains("No OS image write"))
                    #expect(!plan.requirements.isEmpty)
                }
            }
        }
    }

    @Test
    func `A29 fails closed for unusable access files`() async throws {
        try await AuthModesFixture.isolated(
            "./internal/agent/trustedkeys",
            ["TestOpenUnusableFileFailsClosed"]
        )
    }

    @Test
    func `A30 never replaces existing owners or reapplies a consumed seed`() async throws {
        try await AuthModesFixture.isolated(
            "./internal/agent/configpartition",
            [
                "TestApplyTrustedKeysSeed_NeverReplacesExistingKeys",
                "TestApplyTrustedKeysSeed_LeavesAnUnusableSeedInPlace",
                "TestApplyTrustedKeysSeed_NotReappliedAfterReopen",
                "TestApplyTrustedKeysSeed_FailsWhenTheSeedCannotBeInstalled",
            ]
        )
    }

    @Test
    func `A31 refuses registered unmapped unary and streaming handlers for every caller`()
        async throws
    {
        try await AuthModesFixture.isolated(
            "./internal/agent/interceptor",
            ["TestAuthModesA31RegisteredUnmappedCalls"]
        )
    }

    @Test
    func `A24 MCP refuses nonowners before any Cloud request`() async throws {
        try await AuthModesFixture.isolated(
            "./internal/cli/mcp",
            ["TestAuthModesA24MCPBeforeCloud"]
        )
    }

    @Test
    func `A27 sudo keeps the invoking users key and refuses a root replacement`() async throws {
        try await AuthModesFixture.isolated(
            "./internal/cli/localkey",
            ["TestPathUnderSudoIsTheInvokingUsersKey", "TestLoadOrCreateRefusesToCreateUnderSudo"]
        )
    }

    @Test
    func `A29 enrollment takes precedence over an unusable dormant local store`() async throws {
        try await AuthModesFixture.isolated(
            "./internal/agent/services",
            ["TestAuthModesA29EnrolledPrecedence"]
        )
    }

    /** Controlled target records only; this does not establish a live DNS-SD observation. */
    @Test
    func `A20 accepts TXT only when the selected host and shape agree`() throws {
        for shape in AuthModesDiscovery.Shape.allCases {
            let output =
                "service can be reached at dedicated-board.local.:50051\n access=\(shape.rawValue) tls=true"
            #expect(
                try AuthModesDiscovery.txt(output, host: "dedicated-board.local", shape: shape)
                    == .init(resolvedHost: "dedicated-board.local", access: shape)
            )
            #expect(
                try AuthModesDiscovery.txt(output, host: "other-board.local", shape: shape) == nil
            )
            #expect(
                try AuthModesDiscovery.txt(
                    output,
                    host: "dedicated-board.local",
                    shape: shape == .open ? .closed : .open
                ) == nil
            )

        }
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

    /** Controlled read observations, not a mutation retry or a live restart proof. */
    @Test
    func `A18 A19 retries only transient read-only app failures`() throws {
        func diagnostic(_ json: String) throws -> AuthModesReadiness.Diagnostic {
            try JSONDecoder().decode(AuthModesReadiness.Diagnostic.self, from: Data(json.utf8))
        }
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

    /** WDY-4393. A status read on the outgoing listener must not leave the
     owner unable to use the settled Open device. The assertion stays positive. */
    @Test
    func `A23 reconnects Open after polling during restart WDY-4393`() async throws {
        try await AuthModesFixture.isolated(
            "./internal/cli/commands",
            ["TestAuthModesA23ReopenDuringRestart"]
        )
    }
}
