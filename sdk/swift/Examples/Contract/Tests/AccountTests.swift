import Foundation
import XCTest
import WendyCamera

final class AccountTests: XCTestCase {
    @MainActor func testOfflineLoginLifecycle() async throws {
        let settings = Account.Settings(
            authBase: "https://identity.example.invalid", clientID: "orchard",
            identityResource: "https://pki.example.invalid/identity",
            identityEndpoint: "https://identity.example.invalid/v1/identity/certificate",
            cloudResource: "https://cloud.example.invalid/api", cloudGRPC: "api.example.invalid:443",
            relayIssuer: "https://api.example.invalid")
        let account = try await Account(settings: settings)
        defer { account.close() }
        let redirect = try XCTUnwrap(URL(string: "https://orchard.example.invalid/auth/callback"))
        let url = try await account.begin(email: "", redirect: redirect)
        XCTAssertEqual(url.host, "identity.example.invalid")
        XCTAssertEqual(url.path, "/authorize")
        try await account.cancelLogin()
        do {
            _ = try await account.complete(callback: redirect)
            XCTFail("Cancelled login should reject completion")
        } catch is CameraError {}
        _ = try await account.begin(email: "", redirect: redirect)
        try await account.cancelLogin()
        try await account.signOut()
        do {
            _ = try await account.connect(asset: "camera")
            XCTFail("Signed out account should require login")
        } catch CameraError.signIn {}
        account.close()
        do {
            _ = try await account.begin(email: "", redirect: redirect)
            XCTFail("Closed account should reject login")
        } catch CameraError.closed {}
    }
}
