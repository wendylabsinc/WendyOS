import Foundation
import Testing
import WendyE2ETesting

/// Local public-principal interpretation controls, not authenticated Cloud acceptance.
@Suite(.serialized, .enabled(if: WendyE2EMachine.cli.isLocal && WendyE2EMachine.cli.os != .windows))
struct AppsCatalogTests {
    /** Repeated bindings identify one user; non-user and empty identifiers cannot supply the owner. */
    @Test
    func `derives one public user from repeated self bindings`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { _, _ in
            let value = try Self.decode([
                "appCode": "OK", "operatorId": "untrusted-legacy-value",
                "selfPrincipals": [
                    Self.principal("owner"), Self.principal("owner"), Self.principal(""),
                    Self.principal("other", type: "BINDING_PRINCIPAL_TYPE_GROUP"),
                    Self.principal("", type: "BINDING_PRINCIPAL_TYPE_UNSPECIFIED"),
                ],
            ])
            #expect(AppsCatalog.operation == "catalog")
            #expect(value.operatorId == "owner")
        }
    }

    /** Empty and ambiguous self reads fail before any app-owner binding assertion can pass. */
    @Test
    func `rejects no directly bound user and more than one user`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { _, _ in
            let cases = [
                [], [Self.principal("")],
                [Self.principal("group", type: "BINDING_PRINCIPAL_TYPE_GROUP")],
                [Self.principal("first"), Self.principal("second")],
            ]
            for rows in cases {
                #expect(throws: AppsCatalog.Failure.ambiguousSelfPrincipal) {
                    try Self.decode(["appCode": "OK", "selfPrincipals": rows])
                }
            }
        }
    }

    /** A derived historical field cannot replace missing or malformed raw principal rows. */
    @Test
    func `refuses absent null and malformed raw identity evidence`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { _, _ in
            #expect(throws: DecodingError.self) {
                try Self.decode(["appCode": "OK", "operatorId": "claimed-owner"])
            }
            for bad: Any in [NSNull(), "owner", 42, [[:]], [["type": 1, "id": "owner"]]] {
                #expect(throws: DecodingError.self) {
                    try Self.decode(["appCode": "OK", "selfPrincipals": bad])
                }
            }
        }
    }

    /** Match the prior Go cardinality rule for byte-distinct Unicode identifiers. */
    @Test
    func `retains exact byte equality for public identifiers`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { _, _ in
            #expect(throws: AppsCatalog.Failure.ambiguousSelfPrincipal) {
                try Self.decode([
                    "appCode": "OK",
                    "selfPrincipals": [Self.principal("\u{e9}"), Self.principal("e\u{301}")],
                ])
            }
        }
    }

    /** A genuine deleted-app observation retains empty lists and needs no self-permission evidence. */
    @Test
    func `preserves the deleted app observation without a claimed operator`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { _, _ in
            let value = try Self.decode([
                "appCode": "NotFound", "app": NSNull(),
                "releases": [], "deployments": [], "operatorId": "ignored",
            ])
            #expect(value.appCode == "NotFound" && value.app == nil)
            #expect(value.operatorId == nil)
            #expect(value.releases?.isEmpty == true && value.deployments?.isEmpty == true)
        }
    }

    private static func principal(
        _ id: String,
        type: String = "BINDING_PRINCIPAL_TYPE_USER"
    ) -> [String: String] {
        ["type": type, "id": id]
    }

    private static func decode(_ value: [String: Any]) throws -> AppsCatalog {
        try JSONDecoder().decode(
            AppsCatalog.self,
            from: JSONSerialization.data(withJSONObject: value)
        )
    }
}
