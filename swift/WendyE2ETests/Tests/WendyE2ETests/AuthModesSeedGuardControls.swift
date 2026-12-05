import Foundation
import Testing

/// Supplied-string controls from AgentLifecycleGuardControls.swift:10 at
/// 2b3518f1de5d0894b38fd771901bf0761a91042a; no namespace run is inferred.
struct AuthModesSeedGuardControls {
    @Test
    func `namespace identities retain explicit kinds and must differ`() {
        for kind in ["pid", "mnt", "net", "uts"] {
            let actual = "\(kind):[12]"
            #expect(
                AuthModesSeedFixture.privateNamespace(kind, current: actual, outer: "\(kind):[11]")
            )
            for invalid in [actual, "", "pid:12", "other:[11]", "\(kind):[0]", "\(kind):[11]\n"] {
                #expect(
                    !AuthModesSeedFixture.privateNamespace(kind, current: actual, outer: invalid)
                )
                #expect(
                    !AuthModesSeedFixture.privateNamespace(kind, current: invalid, outer: actual)
                )
            }
        }
    }
}
