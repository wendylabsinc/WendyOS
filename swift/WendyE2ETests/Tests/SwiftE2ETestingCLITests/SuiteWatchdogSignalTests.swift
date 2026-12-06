#if os(macOS) || os(Linux)
    import Foundation
    import Subprocess
    import Testing
    @testable import SwiftE2ETestingCLI
    #if os(macOS)
        import Darwin
    #else
        import Glibc
    #endif

    @Suite(.serialized) struct SuiteWatchdogSignalTests {
        @Test func `signal refusal cannot adopt a process without an owned exit`() async throws {
            let unrelated = getpid()
            var rejected = false
            do {
                try await SuiteWatchdog.signalGroup(unrelated, SIGTERM) { target, signal in
                    #expect(target == -unrelated && signal == SIGTERM)
                    errno = EPERM
                    return -1
                }
            } catch {
                #if os(macOS)
                    rejected =
                        String(describing: error).contains("cannot observe suite leader")
                        && String(describing: error).contains("errno \(ECHILD)")
                #else
                    rejected = String(describing: error).contains("errno \(EPERM)")
                #endif
            }
            #expect(rejected && kill(unrelated, 0) == 0)
        }

        @Test func `signal refusal cannot accept a live owned leader`() async throws {
            for refusal in [EPERM, EINVAL] {
                var options = PlatformOptions()
                options.createSession = true
                let result = try await Subprocess.run(
                    .name("/bin/sleep"),
                    arguments: ["30"],
                    platformOptions: options,
                    input: .none,
                    output: .discarded,
                    error: .discarded
                ) { process in
                    let pid = process.processIdentifier.value
                    defer { _ = kill(-pid, SIGKILL) }
                    #expect(getpgid(pid) == pid && kill(pid, 0) == 0)
                    let started = ContinuousClock.now
                    var rejected = false
                    do {
                        try await SuiteWatchdog.signalGroup(pid, SIGTERM) { target, signal in
                            #expect(target == -pid && signal == SIGTERM)
                            errno = refusal
                            return -1
                        }
                    } catch {
                        rejected = String(describing: error).contains("errno \(refusal)")
                    }
                    #expect(rejected)
                    #expect(started.duration(to: .now) < .seconds(5))
                    #expect(kill(pid, 0) == 0)
                }
                #expect(result.terminationStatus == .signaled(SIGKILL))
                #expect(kill(result.processIdentifier.value, 0) == -1 && errno == ESRCH)
                #expect(kill(-result.processIdentifier.value, 0) == -1 && errno == ESRCH)
            }
        }

        #if os(macOS)
            @Test func `Darwin exit transition requires a waitable pinned leader`() async throws {
                let directory = FileManager.default.temporaryDirectory.appendingPathComponent(
                    "suite-exit-transition-" + UUID().uuidString
                )
                try FileManager.default.createDirectory(
                    at: directory,
                    withIntermediateDirectories: false
                )
                defer { try? FileManager.default.removeItem(at: directory) }
                let release = directory.appendingPathComponent("release")
                var options = PlatformOptions()
                options.createSession = true
                let result = try await Subprocess.run(
                    .name("/bin/sh"),
                    arguments: [
                        "-c",
                        #"while [ ! -e "$1" ]; do sleep .01; done; sleep .03; exit 0"#,
                        "fixture", release.path,
                    ],
                    platformOptions: options,
                    input: .none,
                    output: .discarded,
                    error: .discarded
                ) { process in
                    let pid = process.processIdentifier.value
                    // Inject the observed kernel refusal before the actual child
                    // begins exiting. The real non-reaping wait must bridge it.
                    try await SuiteWatchdog.signalGroup(pid, SIGTERM) { target, signal in
                        #expect(target == -pid && signal == SIGTERM)
                        #expect(getpgid(pid) == pid && kill(pid, 0) == 0)
                        #expect(FileManager.default.createFile(atPath: release.path, contents: nil))
                        errno = EPERM
                        return -1
                    }
                    var info = siginfo_t()
                    #expect(waitid(P_PID, id_t(pid), &info, WEXITED | WNOWAIT | WNOHANG) == 0)
                    #expect(info.si_pid == pid && info.si_status == 0)
                }
                #expect(result.terminationStatus == .exited(0))
                #expect(kill(result.processIdentifier.value, 0) == -1 && errno == ESRCH)
                #expect(kill(-result.processIdentifier.value, 0) == -1 && errno == ESRCH)
            }
        #endif
    }
#endif
