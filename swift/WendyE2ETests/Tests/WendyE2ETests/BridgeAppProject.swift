import Foundation

struct BridgeAppProject {
    static func documents(
        app: String,
        image: String,
        mode: BridgeAppFixture.Mode,
        service: String
    ) throws -> (project: String, compose: String) {
        let installer = """
            import os, sys
            from pathlib import Path
            path = "/tmp/bridge_http.py"
            Path(path).write_text(sys.argv[1])
            os.execv(sys.executable, [sys.executable, "-I", path, "serve", "/tmp/bridge-file", "0.0.0.0"])
            """
        var entitlements: [[String: String]] = [["type": "network", "mode": "bridge"]]
        if mode == .avahi { entitlements.append(["type": "avahi"]) }

        let project: [String: Any] = [
            "appId": app,
            "platform": "linux",
            "isolation": "isolated",
            "entitlements": entitlements,
        ]
        let web: [String: Any] = [
            "image": image,
            "command": ["python3", "-I", "-c", installer, service],
        ]
        let compose: [String: Any] = ["services": ["web": web]]

        let projectData = try JSONSerialization.data(
            withJSONObject: project,
            options: [.sortedKeys, .withoutEscapingSlashes]
        )
        let composeData = try JSONSerialization.data(
            withJSONObject: compose,
            options: [.sortedKeys, .withoutEscapingSlashes]
        )
        return (
            String(decoding: projectData, as: UTF8.self),
            String(decoding: composeData, as: UTF8.self)
        )
    }
}
