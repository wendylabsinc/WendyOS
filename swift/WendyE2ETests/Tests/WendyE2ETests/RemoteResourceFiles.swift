import Foundation
import WendyE2ETesting

/// Pin the file helper for this acquisition. Every mutable operation needs a
/// completed target reply before the coordinator may proceed to teardown.
struct RemoteResourceFiles {
    let tool: String
    let supportsRemoval: Bool
    let supportsAttached: Bool

    static func provisioned(_ cli: WendyE2ESession) async throws -> Self? {
        guard !cli.machine.isLocal, cli.machine.os == .macOS || cli.machine.os == .linux,
            let bin = WendyE2EEnvironment.cliTestingToolDirectory
                ?? WendyE2EEnvironment.cliBinDirectory,
            bin.hasPrefix("/"),
            let home = cli.env["HOME"], cli.workingDirectory == home + "/work"
        else { return nil }
        let tool = LocalCLIAssertions.quote(bin + "/swift-e2e-testing")
        let runner = LocalCLIAssertions.quote(bin + "/wendy-e2e-process")
        let answer = try await cli.sh(
            """
            if [ -x \(tool) ] && version=$(\(tool) _resource-files --capability 2>/dev/null) &&
                [ "$version" = resource-files-v1 ]; then
                if removal=$(\(tool) _resource-files --remove-capability 2>/dev/null) &&
                    [ "$removal" = resource-remove-v1 ] &&
                    \(runner) --exec-environment 0 /bin/sh -c 'exit 0' >/dev/null 2>&1; then
                    if attached=$(\(tool) _resource-files --attached-capability 2>/dev/null) &&
                        [ "$attached" = resource-attached-v1 ]; then printf 'native-attached\\n'
                    else printf 'native-remove\\n'; fi
                else printf 'native\\n'; fi
            else printf 'legacy\\n'; fi
            """
        ) { $0 }
        try answer.requireSuccess()
        switch answer.normalizedStdout {
        case "native\n": return Self(tool: tool, supportsRemoval: false, supportsAttached: false)
        case "native-attached\n":
            return Self(
                tool: tool,
                supportsRemoval: true,
                supportsAttached: WendyE2EMachineOS.current != .windows
            )
        case "native-remove\n":
            return Self(tool: tool, supportsRemoval: true, supportsAttached: false)
        case "legacy\n": return nil
        default: throw AppTerminalError("Incomplete CLI-host resource capability reply")
        }
    }

    /// The local SSH exit alone cannot establish that the remote adapter returned.
    static func completed(_ result: WendyE2EShellResult, marker: String) -> Bool {
        guard !result.timedOut, let code = result.status.exitCode, (0..<128).contains(code) else {
            return false
        }
        return result.normalizedStderr.hasSuffix("\n\(marker)=\(code)\n")
    }

    func invoke(
        _ cli: WendyE2ESession,
        command: String,
        marker: String
    ) async throws -> WendyE2EShellResult {
        try await cli.sh(
            """
            {
            status=0
            \(command) || status=$?
            printf '\\n%s=%d\\n' \(LocalCLIAssertions.quote(marker)) "$status" >&2
            exit "$status"
            }
            """
        ) { $0 }
    }
}
