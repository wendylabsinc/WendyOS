import Foundation
import Testing
import WendyE2ETesting

/// Public-row interpretation controls; no saved account or authenticated Cloud request.
@Suite(.serialized, .enabled(if: WendyE2EMachine.cli.isLocal && WendyE2EMachine.cli.os != .windows))
struct AppsOperatorProfileTests {
    /** Duplicate registrations count as rows, while absent registrations and other principals do not. */
    @Test
    func `derives public identity and counts matching registrations`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { _, _ in
            var rows = Self.evidence()
            rows["operatorId"] = "ignored-legacy-claim"
            rows["registeredKeyCount"] = 999
            let value = try Self.decode(rows)
            #expect(value.operatorId == "owner")
            #expect(value.registeredKeyCount == 2)
            #expect(value.matchesExpectedEmail)
        }
    }

    /** An empty directory and a designated-email mismatch remain ordinary observable values. */
    @Test
    func `preserves empty keys and the designated email equality bit`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { _, _ in
            var rows = Self.evidence()
            rows["recipientKeys"] = []
            rows["matchesExpectedEmail"] = false
            let value = try Self.decode(rows)
            #expect(value.registeredKeyCount == 0)
            #expect(!value.matchesExpectedEmail)
        }
    }

    /** No claimed derived value can replace the raw principal, user and registration observations. */
    @Test
    func `refuses missing and malformed public evidence`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { _, _ in
            for field in [
                "selfPrincipals", "userId", "principal", "matchesExpectedEmail", "recipientKeys",
            ] {
                var rows = Self.evidence()
                rows.removeValue(forKey: field)
                #expect(throws: DecodingError.self) { try Self.decode(rows) }
                rows[field] = NSNull()
                #expect(throws: DecodingError.self) { try Self.decode(rows) }
            }
            for bad: Any in [
                "keys", [["principal": "selected"]], [["principal": 4, "hasRegistration": true]],
            ] {
                var rows = Self.evidence()
                rows["recipientKeys"] = bad
                #expect(throws: DecodingError.self) { try Self.decode(rows) }
            }
        }
    }

    /** The GetUser response must agree with the unique directly bound public self identifier. */
    @Test
    func `rejects ambiguous self and a different returned user`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { _, _ in
            for principals in [
                [], [Self.principal("")], [Self.principal("owner"), Self.principal("other")],
            ] {
                var rows = Self.evidence()
                rows["selfPrincipals"] = principals
                #expect(throws: AppsOperatorProfile.Failure.ambiguousSelfPrincipal) {
                    try Self.decode(rows)
                }
            }
            var rows = Self.evidence()
            rows["userId"] = "different"
            #expect(throws: AppsOperatorProfile.Failure.mismatchedUser) { try Self.decode(rows) }
        }
    }

    /** Identifier comparison retains Go's exact-byte behavior rather than canonical Unicode equality. */
    @Test
    func `compares user and registration principals by exact bytes`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { _, _ in
            var rows = Self.evidence()
            rows["selfPrincipals"] = [Self.principal("\u{e9}")]
            rows["userId"] = "e\u{301}"
            #expect(throws: AppsOperatorProfile.Failure.mismatchedUser) { try Self.decode(rows) }
            rows["userId"] = "\u{e9}"
            rows["principal"] = "\u{e9}"
            rows["recipientKeys"] = [Self.key("\u{e9}", true), Self.key("e\u{301}", true)]
            let value = try Self.decode(rows)
            #expect(value.registeredKeyCount == 1)
        }
    }

    private static func principal(_ id: String) -> [String: String] {
        ["type": "BINDING_PRINCIPAL_TYPE_USER", "id": id]
    }

    private static func key(_ principal: String, _ registered: Bool) -> [String: Any] {
        ["principal": principal, "hasRegistration": registered]
    }

    private static func evidence() -> [String: Any] {
        [
            "selfPrincipals": [principal("owner"), principal("owner"), principal("")],
            "userId": "owner", "principal": "selected", "matchesExpectedEmail": true,
            "recipientKeys": [
                key("selected", true), key("selected", false), key("other", true),
                key("selected", true),
            ],
        ]
    }

    private static func decode(_ value: [String: Any]) throws -> AppsOperatorProfile {
        try JSONDecoder().decode(
            AppsOperatorProfile.self,
            from: JSONSerialization.data(withJSONObject: value)
        )
    }
}
