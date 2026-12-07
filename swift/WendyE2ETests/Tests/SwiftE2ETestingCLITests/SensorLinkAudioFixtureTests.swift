import Testing

@testable import SwiftE2ETestingCLI

#if os(Linux)
    import Glibc
#elseif os(macOS)
    import Darwin
#endif

#if os(Linux) || os(macOS)
    @Suite
    struct SensorLinkAudioFixtureTests {
        @Test
        func `requires the hosted Linux runner as an ordinary user`() {
            let environment = ["GITHUB_ACTIONS": "true", "RUNNER_ENVIRONMENT": "github-hosted"]
            #expect(
                SensorLinkAudioFixture.hostIsAuthorized(
                    environment: environment,
                    isLinux: true,
                    effectiveUID: 1001
                )
            )
            #expect(
                !SensorLinkAudioFixture.hostIsAuthorized(
                    environment: environment,
                    isLinux: false,
                    effectiveUID: 1001
                )
            )
            #expect(
                !SensorLinkAudioFixture.hostIsAuthorized(
                    environment: environment,
                    isLinux: true,
                    effectiveUID: 0
                )
            )
            #expect(
                !SensorLinkAudioFixture.hostIsAuthorized(
                    environment: ["GITHUB_ACTIONS": "true"],
                    isLinux: true,
                    effectiveUID: 1001
                )
            )
            #expect(
                !SensorLinkAudioFixture.hostIsAuthorized(
                    environment: ["GITHUB_ACTIONS": "true", "RUNNER_ENVIRONMENT": "self-hosted"],
                    isLinux: true,
                    effectiveUID: 1001
                )
            )
        }

        @Test
        func `bounds every privileged host command with the original timeout`() {
            #expect(
                SensorLinkAudioFixture.boundedRootArguments(
                    timeout: 5,
                    command: ["useradd", "--system", "wendy"]
                ) == ["-n", "timeout", "--kill-after=1s", "5s", "useradd", "--system", "wendy"]
            )
            #expect(
                SensorLinkAudioFixture.boundedRootArguments(
                    timeout: 600,
                    command: ["swift-e2e-testing", "source-restart-loopback"]
                ) == [
                    "-n", "timeout", "--kill-after=1s", "600s", "swift-e2e-testing",
                    "source-restart-loopback",
                ]
            )
        }

        @Test
        func `deletes only the group created with the fixture account`() {
            #expect(
                SensorLinkAudioFixture.shouldRemoveGroup(
                    createdByFixture: true,
                    currentGroupID: "12345",
                    originalGroupID: "12345"
                )
            )
            #expect(
                !SensorLinkAudioFixture.shouldRemoveGroup(
                    createdByFixture: true,
                    currentGroupID: "54321",
                    originalGroupID: "12345"
                )
            )
            #expect(
                !SensorLinkAudioFixture.shouldRemoveGroup(
                    createdByFixture: false,
                    currentGroupID: "12345",
                    originalGroupID: "12345"
                )
            )
            #expect(
                !SensorLinkAudioFixture.shouldRemoveGroup(
                    createdByFixture: true,
                    currentGroupID: nil,
                    originalGroupID: "12345"
                )
            )
        }

        @Test
        func `preserves the seven exact media pass and mutation cases`() {
            let cases = SensorLinkAudioFixture.cases
            #expect(
                cases.map(\.binary) == [
                    "services.test", "pipewire-only.test", "crossed-microphones.test",
                    "lite-microphone.test", "lite-combined-budget.test", "lite-wrong-channel.test",
                    "lite-no-pcm.test",
                ]
            )
            #expect(
                cases.map(\.logName) == [
                    "normal", "pipewire-only", "crossed-microphones", "lite-microphone",
                    "lite-combined-budget", "lite-wrong-channel", "lite-no-pcm",
                ]
            )
            #expect(
                cases.map(\.testName) == [
                    "TestSensorLinkMicrophonesRecordKernelLoopbackWithLivePipeWire",
                    "TestSensorLinkMicrophonesRecordKernelLoopbackWithLivePipeWire",
                    "TestSensorLinkMicrophonesRecordKernelLoopbackWithLivePipeWire",
                    "TestLiteMicrophoneDeliversPCMThroughAuthenticatedKernelLoopback",
                    "TestLiteMicrophoneDeliversPCMThroughAuthenticatedKernelLoopback",
                    "TestLiteMicrophoneDeliversPCMThroughAuthenticatedKernelLoopback",
                    "TestLiteMicrophoneDeliversPCMThroughAuthenticatedKernelLoopback",
                ]
            )
            #expect(cases[0].arguments.isEmpty)
            #expect(
                cases[1].arguments == [
                    "--expect-failure", "--expected-diagnostic",
                    "live SensorLink recording could not start:",
                ]
            )
            #expect(
                cases[2].arguments == [
                    "--expect-failure", "--expected-diagnostic",
                    "kernel recording crossed microphone identities", "--expected-diagnostic",
                    "kernel recording did not preserve exact microphone PCM",
                ]
            )
            #expect(cases[3].arguments.isEmpty)
            #expect(
                cases[4].arguments == [
                    "--expect-failure", "--expected-diagnostic",
                    "Lite microphone ended before kernel capture became live:",
                ]
            )
            #expect(
                cases[5].arguments == [
                    "--expect-failure", "--expected-diagnostic",
                    "Lite microphone did not deliver to its kernel playback writer",
                ]
            )
            #expect(
                cases[6].arguments == [
                    "--expect-failure", "--expected-diagnostic",
                    "kernel microphone consumer did not record two seconds",
                    "--expected-diagnostic",
                    "kernel microphone did not preserve fresh authenticated PCM",
                ]
            )
        }

        @Test
        func `requires every tool before any host mutation`() {
            #expect(SensorLinkAudioFixture.requiredTools.contains("go"))
            #expect(SensorLinkAudioFixture.requiredTools.contains("sudo"))
            #expect(SensorLinkAudioFixture.requiredTools.contains("modprobe"))
            #expect(SensorLinkAudioFixture.requiredTools.contains("pipewire"))
            #expect(SensorLinkAudioFixture.requiredTools.contains("pw-dump"))
            #expect(SensorLinkAudioFixture.requiredTools.contains("arecord"))
            #expect(SensorLinkAudioFixture.requiredTools.contains("aplay"))
            #expect(SensorLinkAudioFixture.requiredTools.contains("timeout"))
            #expect(SensorLinkAudioFixture.requiredTools.contains("getent"))
            #expect(SensorLinkAudioFixture.requiredTools.contains("useradd"))
            #expect(SensorLinkAudioFixture.requiredTools.contains("id"))
            #expect(SensorLinkAudioFixture.requiredTools.contains("udevadm"))
            #expect(SensorLinkAudioFixture.requiredTools.contains("userdel"))
            #expect(SensorLinkAudioFixture.requiredTools.contains("groupdel"))
            #expect(SensorLinkAudioFixture.requiredTools.contains("pkill"))
            #expect(SensorLinkAudioFixture.requiredTools.contains("pgrep"))
            #expect(SensorLinkAudioFixture.requiredTools.contains("install"))
            #expect(SensorLinkAudioFixture.requiredTools.contains("chown"))
            #expect(SensorLinkAudioFixture.requiredTools.contains("rm"))
            #expect(SensorLinkAudioFixture.requiredTools.contains("env"))
            #expect(
                Set(SensorLinkAudioFixture.requiredTools).count
                    == SensorLinkAudioFixture.requiredTools.count
            )
        }
        @Test
        func `preserves the original interrupt exit statuses after cleanup`() {
            #expect(SensorLinkAudioFixture.signalExitCode(SIGINT) == 130)
            #expect(SensorLinkAudioFixture.signalExitCode(SIGTERM) == 143)
        }
    }
#endif
