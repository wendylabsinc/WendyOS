import ArgumentParser
import Testing

@testable import SwiftE2ETestingCLI

#if os(macOS) || os(Linux)
    struct CameraDHCPFixtureTests {
        @Test func callbackModeRequiresItsExplicitMarker() {
            #expect(!CameraDHCPCallback.isRequested(environment: [:]))
            #expect(
                !CameraDHCPCallback.isRequested(environment: [
                    CameraDHCPCallback.environmentKey: "true"
                ])
            )
            #expect(
                CameraDHCPCallback.isRequested(environment: [
                    CameraDHCPCallback.environmentKey: "1"
                ])
            )
        }

        @Test func callbackReadsBusyBoxEventFromItsFirstArgument() throws {
            #expect(try CameraDHCPCallback.event(arguments: ["bound"]) == "bound")
            #expect(try CameraDHCPCallback.event(arguments: ["deconfig", "client0"]) == "deconfig")
            #expect(throws: ValidationError.self) {
                try CameraDHCPCallback.event(arguments: [])
            }
        }

        @Test func acceptsEquivalentMasksAndRequiresBothEndpointsOnTheSameSegment() throws {
            var env = ["ip": "10.98.0.50", "serverid": "10.98.0.1"]
            for mask in ["24", "024", "255.255.255.0", "0.0.0.255"] {
                env["subnet"] = mask
                let (client, server) = try CameraDHCPBinding.addresses(env)
                #expect(client == env["ip"])
                #expect(server == env["serverid"])
            }
            for mask in ["", "+24", "16", "255.255.0.255"] {
                env["subnet"] = mask
                #expect(throws: ValidationError.self) { try CameraDHCPBinding.addresses(env) }
            }
            env["subnet"] = "24"
            for server in ["10.98.1.1", "invalid", "10.98.0.001"] {
                env["serverid"] = server
                #expect(throws: ValidationError.self) { try CameraDHCPBinding.addresses(env) }
            }
        }
    }
#endif
