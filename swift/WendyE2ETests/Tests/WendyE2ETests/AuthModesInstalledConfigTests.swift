import Foundation
import Testing
import WendyE2ETesting

/// Inert local installed-copy controls, not enrollment or live-fixture evidence.
@Suite(.enabled(if: authModesLocalTestsSupported, "Requires a local POSIX CLI"))
struct AuthModesInstalledConfigTests {
    private let endpoint = "metadata-only.invalid:443"
    private let tenant = "metadata-only"

    private struct Input {
        let name: String
        let data: Data
        let accepted: Bool
    }

    private func inputs(_ valid: [String: Any]) throws -> [Input] {
        let session = (valid["auth"] as! [[String: Any]])[0]
        let certificates = session["certificates"] as! [Any]
        var result = [Input]()
        func append(_ name: String, _ auth: Any, accepted: Bool = false) throws {
            var object = valid
            object["auth"] = auth
            result.append(
                Input(
                    name: name,
                    data: try JSONSerialization.data(withJSONObject: object),
                    accepted: accepted
                )
            )
        }
        try append("matching installed metadata", [session], accepted: true)
        try append("empty sessions", [])
        try append("two sessions", [session, session])
        let variants: [(String, String, Any)] = [
            ("empty certificates", "certificates", [] as Any),
            ("two certificates", "certificates", certificates + certificates),
            ("different endpoint", "cloudGRPC", "other.invalid:443"),
            (
                "different tenant", "certificates",
                [
                    [
                        "principalUri": "spiffe://wendy.sh/tenant/other/operator/inert"
                    ]
                ]
            ),
            (
                "different principal type", "certificates",
                [
                    [
                        "principalUri": "spiffe://wendy.sh/tenant/" + tenant + "/device/inert"
                    ]
                ]
            ),
            ("missing principal URI", "certificates", [[:]]),
            ("nonstring principal URI", "certificates", [["principalUri": 7]]),
        ]
        for (name, field, value) in variants {
            var changed = session
            changed[field] = value
            try append(name, [changed])
        }
        for (name, value) in [
            ("missing session object", [NSNull()] as Any),
            ("nonarray sessions", "not an array"),
        ] { try append(name, value) }
        result.append(Input(name: "malformed document", data: Data("{".utf8), accepted: false))
        var invalidUTF8 = try JSONSerialization.data(withJSONObject: valid)
        let marker = valid["inertMetadataControl"] as! String
        invalidUTF8[invalidUTF8.range(of: Data(marker.utf8))!.lowerBound] = 0xff
        result.append(Input(name: "invalid UTF8", data: invalidUTF8, accepted: false))
        var trailingComma = try JSONSerialization.data(withJSONObject: valid)
        trailingComma.removeLast()
        trailingComma.append(contentsOf: Data(",}".utf8))
        result.append(Input(name: "trailing comma", data: trailingComma, accepted: false))
        return result
    }

    private func withInstalled(
        recorder: WendyE2ERecorder,
        _ body: (WendyE2ESession, URL, Data) async throws -> Void
    ) async throws {
        try #require(WendyE2EEnvironment.isolation != .none)
        let root = try AuthModesInstallerFixture.privateRoot()
        defer {
            if FileManager.default.fileExists(atPath: root.path) {
                AuthModesInstallerFixture.remove(root)
            }
        }
        let source = root.appendingPathComponent("source.json")
        let home = root.appendingPathComponent("home")
        let directory = home.appendingPathComponent(".wendy")
        let installed = directory.appendingPathComponent("config.json")
        let marker = "metadata-control-inert-" + UUID().uuidString
        let object: [String: Any] = [
            "inertMetadataControl": marker,
            "auth": [
                [
                    "cloudGRPC": endpoint,
                    "certificates": [
                        [
                            "principalUri": "spiffe://wendy.sh/tenant/" + tenant + "/operator/inert"
                        ]
                    ],
                ]
            ],
        ]
        let original = try JSONSerialization.data(withJSONObject: object)
        try original.write(to: source)
        try FileManager.default.setAttributes([.posixPermissions: 0o600], ofItemAtPath: source.path)
        let cli = try await WendyE2ESession.begin(
            for: WendyE2EMachine.cli,
            workingDirectory: root.path,
            env: ["HOME": home.path, "WENDY_CONFIG_DIR": directory.path],
            recorder: recorder
        )
        var failure: (any Error)?
        do {
            try await CLIAndAgentScenario.installCLIAuthFixture(into: cli, source: source.path)
            let copiedExactly = try Data(contentsOf: installed) == original
            try #require(copiedExactly)
            let attributes = try FileManager.default.attributesOfItem(atPath: installed.path)
            try #require((attributes[.posixPermissions] as? NSNumber)?.intValue == 0o600)
            try await body(cli, installed, original)
        } catch { failure = error }
        do { try await cli.end() } catch { failure = failure ?? error }
        // end() is currently a no-op. Remove both copies ourselves on success
        // and thrown failures, then verify absence before rethrowing the error.
        let sourceUnchanged = (try? Data(contentsOf: source)) == original
        try FileManager.default.removeItem(at: root)
        try #require(!FileManager.default.fileExists(atPath: installed.path))
        try #require(!FileManager.default.fileExists(atPath: source.path))
        try #require(!FileManager.default.fileExists(atPath: root.path))
        try #require(sourceUnchanged)
        for path in try FileManager.default.subpathsOfDirectory(atPath: recorder.testDirectoryPath)
        {
            let url = URL(fileURLWithPath: recorder.testDirectoryPath).appendingPathComponent(path)
            if let bytes = try? Data(contentsOf: url) {
                let omitted =
                    bytes.range(of: Data(marker.utf8)) == nil
                    && bytes.range(of: original) == nil
                try #require(omitted, "Metadata payload must not enter retained artifacts")
            }
        }
        print("Private metadata source, installed copy and HOME removed after scenario exit")
        if let failure { throw failure }
    }

    @Test(.timeLimit(.minutes(1)))
    func `installed metadata matches the original predicate without disclosing inputs`()
        async throws
    {
        let recorder = try WendyE2ERecorder(
            filePath: #filePath,
            function: #function,
            line: #line
        )
        try await withInstalled(recorder: recorder) { cli, installed, original in
            let object = try #require(
                try AuthModesJSON.object(String(decoding: original, as: UTF8.self))
                    as? [String: Any]
            )
            let marker = object["inertMetadataControl"] as! String
            for input in try inputs(object) {
                try input.data.write(to: installed)
                var accepted = false
                do {
                    try AuthModesInstalledConfig.validate(cli, endpoint: endpoint, tenant: tenant)
                    accepted = true
                } catch let error as AuthModesInstalledConfig.Failure
                    where error == .invalidMetadata
                {
                    let sanitized = !String(reflecting: error).contains(marker)
                    try #require(sanitized)
                }
                let unchanged = try Data(contentsOf: installed) == input.data
                try #require(unchanged, "Metadata validation must be read-only")
                try #require(accepted == input.accepted, "Metadata case: \(input.name)")
                print("Metadata control: \(input.name) — accepted=\(accepted)")
            }
            // The source is still valid while installed-copy refusals above are
            // observed; no fallback to the selected source is permitted.
        }
    }

    @Test(.timeLimit(.minutes(1)))
    func `installed metadata cleanup runs after a rejected scenario body`() async throws {
        let recorder = try WendyE2ERecorder(
            filePath: #filePath,
            function: #function,
            line: #line
        )
        var rejected = false
        do {
            try await withInstalled(recorder: recorder) { cli, installed, original in
                let object = try #require(
                    try AuthModesJSON.object(String(decoding: original, as: UTF8.self))
                        as? [String: Any]
                )
                var invalid = object
                invalid["auth"] = []
                try JSONSerialization.data(withJSONObject: invalid).write(to: installed)
                try AuthModesInstalledConfig.validate(cli, endpoint: endpoint, tenant: tenant)
            }
        } catch AuthModesInstalledConfig.Failure.invalidMetadata { rejected = true }
        try #require(rejected)
    }
}
