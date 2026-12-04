import Foundation
import Testing
import WendyE2ETesting

/// Local nonsecret identifier normalization controls, not rotation or authentication acceptance.
@Suite(.serialized, .enabled(if: WendyE2EMachine.cli.isLocal && WendyE2EMachine.cli.os != .windows))
struct AppsKeyMaterialTests {
    /** Current observations derive sorted unique identifiers without reading wraps or sealed bytes. */
    @Test
    func `normalizes both identifier arrays independently`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { _, _ in
            let value = try Self.decode([
                "keyIds": ["beta", "alpha", "beta", "gamma"],
                "sealedKeyIds": ["second", "first", "second"],
            ])
            #expect(value.keyIds == ["alpha", "beta", "gamma"])
            #expect(value.sealedKeyIds == ["first", "second"])
        }
    }

    /** Keep empty results and empty identifier values exactly as the previous Go normalization did. */
    @Test
    func `preserves empty arrays and existing identifier values`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { _, _ in
            let empty = try Self.decode(["keyIds": [], "sealedKeyIds": []])
            #expect(empty.keyIds.isEmpty && empty.sealedKeyIds.isEmpty)
            let value = try Self.decode(["keyIds": ["", "a", ""], "sealedKeyIds": ["b", ""]])
            #expect(value.keyIds == ["", "a"])
            #expect(value.sealedKeyIds == ["", "b"])
        }
    }

    /** Match exact UTF-8 ordering/deduplication rather than Swift's canonical String equality. */
    @Test
    func `retains distinct byte representations while sorting identifiers`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { _, _ in
            let composed = "\u{e9}"
            let decomposed = "e\u{301}"
            let value = try Self.decode([
                "keyIds": [composed, "z", decomposed, composed], "sealedKeyIds": [],
            ])
            #expect(value.keyIds.count == 3)
            #expect(
                value.keyIds.map { Data($0.utf8) }
                    == [decomposed, "z", composed].map { Data($0.utf8) }
            )
        }
    }

    /** Missing, null, non-array or non-string fields remain malformed observations, not empty proof. */
    @Test
    func `refuses absent or malformed identifier arrays`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { _, _ in
            for key in ["keyIds", "sealedKeyIds"] {
                var missing: [String: Any] = ["keyIds": [], "sealedKeyIds": []]
                missing.removeValue(forKey: key)
                #expect(throws: DecodingError.self) { try Self.decode(missing) }
                for bad: Any in [NSNull(), "not an array", 123, [NSNull()], [1]] {
                    var value: [String: Any] = ["keyIds": [], "sealedKeyIds": []]
                    value[key] = bad
                    #expect(throws: DecodingError.self) { try Self.decode(value) }
                }
            }
        }
    }

    /** Existing refusal/no-change and successful-rotation comparisons retain identifier-set meaning. */
    @Test
    func `keeps unchanged and newly rotated identifier comparisons`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { _, _ in
            let before = try Self.decode(["keyIds": ["b", "a"], "sealedKeyIds": ["d", "c"]])
            let unchanged = try Self.decode([
                "keyIds": ["a", "b", "a"], "sealedKeyIds": ["c", "d"],
            ])
            #expect(before.keyIds == unchanged.keyIds)
            #expect(before.sealedKeyIds == unchanged.sealedKeyIds)
            let rotated = try Self.decode([
                "keyIds": ["new", "a", "b"], "sealedKeyIds": ["new", "c", "d"],
            ])
            #expect(Set(rotated.keyIds).subtracting(before.keyIds) == ["new"])
            #expect(Set(rotated.sealedKeyIds).subtracting(before.sealedKeyIds) == ["new"])
        }
    }

    private static func decode(_ value: [String: Any]) throws -> AppsKeyMaterial {
        try JSONDecoder().decode(
            AppsKeyMaterial.self,
            from: JSONSerialization.data(withJSONObject: value)
        )
    }
}
