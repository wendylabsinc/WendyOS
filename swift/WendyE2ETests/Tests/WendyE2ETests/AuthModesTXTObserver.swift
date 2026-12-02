import Foundation
import Testing
import WendyE2ETesting

#if canImport(Darwin)
    import Darwin
#endif

/// Exact selected-service resolution, never browsing. The ordinary long-lived
/// resolver is observed for three seconds and reaped through the shared owner.
/// Target, service and interface attribution remain the parser's responsibility.
enum AuthModesTXTObserver {
    enum Failure: Error { case deadline, resolverFailed }

    static func observe(
        _ cli: WendyE2ESession,
        target: AuthModesDiscovery.Target,
        interfaceIndex: UInt32
    ) async throws -> AuthModesDiscovery.TXTObservation {
        #if os(macOS)
            try #require(cli.machine.isLocal && interfaceIndex > 0)
            let interface = interfaceIndex == UInt32.max ? ["-lo"] : ["-i", String(interfaceIndex)]
            let deadline = ContinuousClock.now.advanced(by: .seconds(20))
            while ContinuousClock.now < deadline {
                let output = try await cli.withProcess(
                    executable: "/usr/bin/dns-sd",
                    arguments: interface + ["-L", target.instance, target.serviceType, "local."],
                    mode: .pipes,
                    timeoutSeconds: 6,
                    terminationGraceSeconds: 2,
                    recording: .privateCommand
                ) { process in
                    let window = ContinuousClock.now.advanced(by: .seconds(3))
                    do {
                        while (try await process.readStdout(deadline: window)) != nil {}
                    } catch WendyE2ELiveProcessError.deadlineExceeded(operation: "read") {
                        // DNS-SD lookups are intentionally long-lived. Complete the
                        // observation window before parsing, including duplicate answers.
                    }
                    do {
                        try await process.signal(SIGTERM, deadline: .now.advanced(by: .seconds(2)))
                    } catch WendyE2ELiveProcessError.alreadyExited {}
                    let exit = try await process.wait(deadline: .now.advanced(by: .seconds(2)))
                    let out = Data(try await process.stdoutSnapshot())
                    let err = Data(try await process.stderrSnapshot())
                    try AuthModesDirectCLI.requirePublic(out, err)
                    guard !exit.timedOut, err.isEmpty,
                        exit.isSuccess || exit.signal == SIGTERM
                    else { throw Failure.resolverFailed }
                    return String(decoding: out, as: UTF8.self)
                }
                if let result = try AuthModesDiscovery.resolvedTXT(
                    output,
                    target: target,
                    interfaceIndex: interfaceIndex
                ) {
                    return result
                }
                try await Task.sleep(for: .milliseconds(200))
            }
            throw Failure.deadline
        #else
            throw Failure.resolverFailed
        #endif
    }
}
