import Foundation
import Testing

@testable import SwiftE2ETestingCLI

@Suite
struct HostedAudioModulesTests {
    @Test
    func `pins the exact Ubuntu archive bytes and source locations`() {
        let azure = HostedAudioModulesContract.pins["7.0.0-1017-azure"]!
        let aws = HostedAudioModulesContract.pins["7.0.0-1014-aws"]!

        #expect(azure.archivePins[0].name == "linux-azure-7.0_7.0.0.orig.tar.gz")
        #expect(azure.archivePins[0].size == 254_937_830)
        #expect(
            azure.archivePins[0].sha256
                == "c6343795c8c7e4feff55f5b309365c8e0eaf49cd6abcb412e32315313f149536"
        )
        #expect(azure.archivePins[1].size == 4_121_122)
        #expect(
            azure.archivePins[1].sha256
                == "067230d08d88c8cb4218a9b154c78d060b61ec925961cc08db1e42af07a26635"
        )
        #expect(aws.archivePins[1].size == 5_011_007)
        #expect(
            aws.archivePins[1].sha256
                == "9742a626b2eb81b9fd8ae9e083b4b4c4c96f161c021bd6f838273ea0a95ef581"
        )
        #expect(
            HostedAudioModulesContract.archiveBaseURLs(for: aws) == [
                "https://archive.ubuntu.com/ubuntu/pool/main/l/linux-aws-7.0/",
                "https://launchpad.net/ubuntu/+archive/primary/+sourcefiles/linux-aws-7.0/7.0.0-1014.14~24.04.1/",
            ]
        )
    }

    @Test
    func `falls back only for unavailable transfers and verifies successful downloads`() {
        #expect(
            HostedAudioModulesContract.downloadDisposition(
                commandSucceeded: false,
                timedOut: false,
                locationIndex: 0,
                locationCount: 2
            ) == .tryNextLocation
        )
        #expect(
            HostedAudioModulesContract.downloadDisposition(
                commandSucceeded: false,
                timedOut: true,
                locationIndex: 1,
                locationCount: 2
            ) == .unavailable
        )
        #expect(
            HostedAudioModulesContract.downloadDisposition(
                commandSucceeded: true,
                timedOut: false,
                locationIndex: 0,
                locationCount: 2
            ) == .verify
        )
        #expect(
            HostedAudioModulesContract.downloadDisposition(
                commandSucceeded: true,
                timedOut: true,
                locationIndex: 0,
                locationCount: 2
            ) == .tryNextLocation
        )
    }

    @Test(arguments: [
        ("true", "github-hosted", true, UInt32(1000), true),
        ("", "github-hosted", true, UInt32(1000), false),
        ("true", "self-hosted", true, UInt32(1000), false),
        ("true", "github-hosted", false, UInt32(1000), false),
        ("true", "github-hosted", true, UInt32(0), false),
    ])
    func `allows preparation only on the ordinary GitHub hosted Linux runner`(
        actions: String,
        runner: String,
        linux: Bool,
        uid: UInt32,
        allowed: Bool
    ) {
        #expect(
            HostedAudioModulesContract.permitsHostedPreparation(
                environment: ["GITHUB_ACTIONS": actions, "RUNNER_ENVIRONMENT": runner],
                isLinux: linux,
                effectiveUID: uid
            ) == allowed
        )
    }

    @Test
    func `validates exact Azure and AWS header contracts`() throws {
        let fixture = try HeaderFixture()
        defer { fixture.remove() }

        try fixture.write(
            release: "7.0.0-1017-azure",
            config: "# CONFIG_SOUND is not set\nCONFIG_MODULES=y\nCONFIG_MODVERSIONS=y\n"
        )
        #expect(
            try HostedAudioModulesContract.validateHeaders(
                headers: fixture.headers,
                release: "7.0.0-1017-azure",
                machine: "x86_64",
                version: "7.0.0-1017.17~24.04.1"
            ).buildSoundcore
        )

        try fixture.write(
            release: "7.0.0-1014-aws",
            config:
                "CONFIG_SOUND=m\n# CONFIG_SND is not set\nCONFIG_MODULES=y\nCONFIG_MODVERSIONS=y\n"
        )
        #expect(
            try !HostedAudioModulesContract.validateHeaders(
                headers: fixture.headers,
                release: "7.0.0-1014-aws",
                machine: "x86_64",
                version: "7.0.0-1014.14~24.04.1"
            ).buildSoundcore
        )
    }

    @Test
    func `rejects changed kernel config release architecture and symbol versions`() throws {
        let fixture = try HeaderFixture()
        defer { fixture.remove() }
        let valid = "# CONFIG_SOUND is not set\nCONFIG_MODULES=y\nCONFIG_MODVERSIONS=y\n"

        try fixture.write(release: "7.0.0-1017-azure", config: valid)
        #expect(throws: (any Error).self) {
            try HostedAudioModulesContract.validateHeaders(
                headers: fixture.headers,
                release: "7.0.0-1017-azure",
                machine: "aarch64",
                version: "7.0.0-1017.17~24.04.1"
            )
        }
        #expect(throws: (any Error).self) {
            try HostedAudioModulesContract.validateHeaders(
                headers: fixture.headers,
                release: "7.0.0-1018-azure",
                machine: "x86_64",
                version: "7.0.0-1017.17~24.04.1"
            )
        }

        for config in [
            valid.replacingOccurrences(of: "# CONFIG_SOUND is not set", with: "CONFIG_SOUND=m"),
            valid.replacingOccurrences(of: "CONFIG_MODVERSIONS=y", with: ""),
            valid + "CONFIG_MODULE_SIG_FORCE=y\n",
        ] {
            try fixture.write(release: "7.0.0-1017-azure", config: config)
            #expect(throws: (any Error).self) {
                try HostedAudioModulesContract.validateHeaders(
                    headers: fixture.headers,
                    release: "7.0.0-1017-azure",
                    machine: "x86_64",
                    version: "7.0.0-1017.17~24.04.1"
                )
            }
        }
        try fixture.write(release: "7.0.0-1017-azure", config: valid, symbols: Data())
        #expect(throws: (any Error).self) {
            try HostedAudioModulesContract.validateHeaders(
                headers: fixture.headers,
                release: "7.0.0-1017-azure",
                machine: "x86_64",
                version: "7.0.0-1017.17~24.04.1"
            )
        }
    }

    @Test
    func `checks both archive size and streamed SHA256`() throws {
        let fixture = try HeaderFixture()
        defer { fixture.remove() }
        let bytes = Data("abc".utf8)
        let file = fixture.root.appendingPathComponent("sample.tar.gz")
        try bytes.write(to: file)
        let pin = HostedAudioArchivePin(
            name: file.lastPathComponent,
            size: 3,
            sha256: "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
        )
        try HostedAudioModulesContract.verifyArchive(file, pin: pin)
        #expect(throws: (any Error).self) {
            try HostedAudioModulesContract.verifyArchive(
                file,
                pin: HostedAudioArchivePin(name: pin.name, size: 4, sha256: pin.sha256)
            )
        }
        #expect(throws: (any Error).self) {
            try HostedAudioModulesContract.verifyArchive(
                file,
                pin: HostedAudioArchivePin(
                    name: pin.name,
                    size: 3,
                    sha256: String(repeating: "0", count: 64)
                )
            )
        }
    }

    @Test
    func `keeps the packaged AWS soundcore out of the fixture build`() {
        let azure = HostedAudioModulesContract.pins["7.0.0-1017-azure"]!
        let aws = HostedAudioModulesContract.pins["7.0.0-1014-aws"]!
        let headers = URL(fileURLWithPath: "/exact-headers")
        let sound = URL(fileURLWithPath: "/owned/sound")
        let azureArgs = HostedAudioModulesContract.buildArguments(
            headers: headers,
            sound: sound,
            pin: azure
        )
        let awsArgs = HostedAudioModulesContract.buildArguments(
            headers: headers,
            sound: sound,
            pin: aws
        )

        #expect(
            HostedAudioModulesContract.requiredModules(for: azure)
                == HostedAudioModulesContract.modules
        )
        #expect(
            HostedAudioModulesContract.requiredModules(for: aws)
                == Array(HostedAudioModulesContract.modules.dropFirst())
        )
        #expect(
            azureArgs == [
                "-j2", "-C", "/exact-headers", "M=/owned/sound", "CC=x86_64-linux-gnu-gcc-13",
                "CONFIG_SOUND=m", "CONFIG_SND=m", "CONFIG_SND_TIMER=m", "CONFIG_SND_PCM=m",
                "CONFIG_SND_ALOOP=m", "CONFIG_SND_PCM_TIMER=y", "CONFIG_SND_PROC_FS=y",
                "CONFIG_SND_VERBOSE_PROCFS=y",
                "KCFLAGS=-DCONFIG_SOUND_MODULE=1 -DCONFIG_SND_MODULE=1 -DCONFIG_SND_TIMER_MODULE=1 -DCONFIG_SND_PCM_MODULE=1 -DCONFIG_SND_ALOOP_MODULE=1 -DCONFIG_SND_PCM_TIMER=1 -DCONFIG_SND_PROC_FS=1 -DCONFIG_SND_VERBOSE_PROCFS=1",
                "modules",
            ]
        )
        #expect(awsArgs.contains("CONFIG_SOUND="))
        #expect(!awsArgs.contains("CONFIG_SOUND=m"))
        #expect(!awsArgs.contains(where: { $0.contains("-DCONFIG_SOUND_MODULE") }))
        #expect(!awsArgs.contains("KBUILD_MODPOST_WARN=1"))
    }

    @Test
    func `accepts only the exact packaged AWS soundcore path owner version and ABI`() throws {
        let release = "7.0.0-1014-aws"
        let package = "linux-modules-\(release)"
        let expected = URL(fileURLWithPath: "/lib/modules/\(release)/kernel/sound/soundcore.ko.zst")
        let valid: (URL, Bool, String, String, String, String) = (
            expected,
            true,
            "\(package): \(expected.path)",
            "7.0.0-1014.14~24.04.1",
            "\(release) SMP modversions",
            "7.0.0-1014.14~24.04.1"
        )
        try validateSoundcore(valid, expected: expected, package: package, release: release)

        let invalid: [(URL, Bool, String, String, String, String)] = [
            (URL(fileURLWithPath: "/tmp/soundcore.ko"), true, valid.2, valid.3, valid.4, valid.5),
            (valid.0, false, valid.2, valid.3, valid.4, valid.5),
            (valid.0, true, "another-package: \(expected.path)", valid.3, valid.4, valid.5),
            (valid.0, true, valid.2, "wrong-version", valid.4, valid.5),
            (valid.0, true, valid.2, valid.3, "7.0.0-1013-aws SMP modversions", valid.5),
            (valid.0, true, valid.2, valid.3, "\(release) SMP", valid.5),
        ]
        for result in invalid {
            #expect(throws: (any Error).self) {
                try validateSoundcore(
                    result,
                    expected: expected,
                    package: package,
                    release: release
                )
            }
        }
    }

    @Test
    func `selects only the pinned Ubuntu sound patches without rewriting bytes`() throws {
        let pin = HostedAudioModulesContract.pins["7.0.0-1017-azure"]!
        let soundPatch =
            "--- linux-azure-7.0-7.0.0.orig/sound/core/init.c\n+++ linux-azure-7.0-7.0.0/sound/core/init.c\n@@ -1 +1 @@\n-old\n+new\n"
        let kernelPatch =
            "--- linux-azure-7.0-7.0.0.orig/kernel/exit.c\n+++ linux-azure-7.0-7.0.0/kernel/exit.c\n@@ -1 +1 @@\n-kernel\n+kernel\n"
        let laterSoundPatch =
            "--- linux-azure-7.0-7.0.0.orig/sound/drivers/aloop.c\n+++ linux-azure-7.0-7.0.0/sound/drivers/aloop.c\n@@ -1 +1 @@\n-old\n+new\n"

        #expect(
            try HostedAudioModulesContract.selectedSoundPatch(
                soundPatch + kernelPatch + laterSoundPatch,
                pin: pin
            ) == soundPatch + laterSoundPatch
        )
        #expect(throws: (any Error).self) {
            try HostedAudioModulesContract.selectedSoundPatch(kernelPatch, pin: pin)
        }
    }

    @Test
    func `accepts only unique regular files and directories under the sound subtree`() throws {
        let listing = """
            drwxr-xr-x 0/0 0 2024-01-01 00:00 linux-7.0/sound/
            drwxr-xr-x 0/0 0 2024-01-01 00:00 linux-7.0/sound/core/
            -rw-r--r-- 0/0 1 2024-01-01 00:00 linux-7.0/sound/core/init.c
            -rw-r--r-- 0/0 9 2024-01-01 00:00 linux-7.0/kernel/ignored.c
            """
        #expect(
            try HostedAudioModulesContract.validateTarListing(listing).map(\.path) == [
                "linux-7.0/sound/", "linux-7.0/sound/core/", "linux-7.0/sound/core/init.c",
            ]
        )
    }

    @Test(arguments: [
        "lrwxrwxrwx 0/0 0 2024-01-01 00:00 linux-7.0/sound/link -> /tmp/outside",
        "hrw-r--r-- 0/0 0 2024-01-01 00:00 linux-7.0/sound/hardlink link",
        "prw-r--r-- 0/0 0 2024-01-01 00:00 linux-7.0/sound/pipe",
        "crw-r--r-- 0/0 0 2024-01-01 00:00 linux-7.0/sound/device",
        "-rw-r--r-- 0/0 1 2024-01-01 00:00 linux-7.0/sound/../escape",
        "-rw-r--r-- 0/0 1 2024-01-01 00:00 linux-7.0/sound//empty-component",
        "-rw-r--r-- 0/0 1 2024-01-01 00:00 linux-7.0/sound/regular-with-directory-slash/",
    ])
    func `rejects unsafe and special members in the sound subtree`(line: String) {
        #expect(throws: (any Error).self) {
            try HostedAudioModulesContract.validateTarListing(line)
        }
    }

    @Test
    func `rejects duplicate sound member paths`() {
        let line = "-rw-r--r-- 0/0 1 2024-01-01 00:00 linux-7.0/sound/core/init.c"
        #expect(throws: (any Error).self) {
            try HostedAudioModulesContract.validateTarListing(line + "\n" + line)
        }
    }

    private func validateSoundcore(
        _ result: (URL, Bool, String, String, String, String),
        expected: URL,
        package: String,
        release: String
    ) throws {
        try HostedAudioModulesContract.validatePackagedSoundcore(
            expectedPath: expected,
            resolvedPath: result.0,
            fileExists: result.1,
            package: package,
            owner: result.2,
            installedVersion: result.3,
            expectedVersion: result.5,
            vermagic: result.4,
            release: release
        )
    }

    private struct HeaderFixture {
        let root = FileManager.default.temporaryDirectory
            .appendingPathComponent("hosted-audio-modules-\(UUID().uuidString)", isDirectory: true)
        var headers: URL { root.appendingPathComponent("headers", isDirectory: true) }

        init() throws {
            try FileManager.default.createDirectory(
                at: headers.appendingPathComponent("include/config", isDirectory: true),
                withIntermediateDirectories: true
            )
        }

        func write(release: String, config: String, symbols: Data = Data("symbols".utf8)) throws {
            try Data("\(release)\n".utf8).write(
                to: headers.appendingPathComponent("include/config/kernel.release")
            )
            try Data(config.utf8).write(to: headers.appendingPathComponent(".config"))
            try symbols.write(to: headers.appendingPathComponent("Module.symvers"))
        }

        func remove() { try? FileManager.default.removeItem(at: root) }
    }
}
