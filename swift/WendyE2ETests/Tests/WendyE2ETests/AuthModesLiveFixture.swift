import Foundation
import Testing
import WendyE2ETesting

#if os(macOS)
    import Darwin
#elseif os(Linux)
    import Glibc
#endif

@Suite(.serialized)
struct AuthModesLiveAcceptance {}

let authModesDiscoverySupported =
    WendyE2EMachine.cli.os == .macOS
    && ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_DISCOVERY"] == "true"

let authModesLiveEnabled =
    ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_LIVE"] == "true"

/// Resource-specific, externally booked Open board. This fixture never reserves,
/// installs, flashes or updates a board. A private recovery directory retains the
/// generated keys and journal until cleanup is verified, including after a kill.
struct AuthModesLiveFixture: Sendable, Decodable {
    let device: String
    let resource: String
    let holder: String
    let recoveryDirectory: String
    let cloudGRPC: String?
    let tenant: String?
    let mdnsInstance: String?
    let disposableEnrollment: Bool

    var owner: String { recoveryDirectory + "/owner" }
    func config(_ role: String) -> String { recoveryDirectory + "/" + role }
    func command(_ role: String = "owner", json: Bool = false) -> String {
        "env WENDY_RUN_NO_CLOUD_FALLBACK=1 WENDY_CONFIG_DIR=\(AuthModesFixture.quote(config(role))) wendy --json=\(json) --device \(AuthModesFixture.quote(device))"
    }

    static func load() throws -> Self {
        let env = ProcessInfo.processInfo.environment
        let path = try #require(
            env["WENDY_E2E_AUTH_MODES_TARGET"],
            "Select a private target JSON file"
        )
        let fixture = try JSONDecoder().decode(
            Self.self,
            from: Data(contentsOf: URL(fileURLWithPath: path))
        )
        try #require(authModesLocalTestsSupported && WendyE2EEnvironment.isolation != .none)
        try #require((env["WENDY_AGENT_SOCKET"] ?? "").isEmpty)
        try #require((env["WENDY_CLOUD_INSECURE"] ?? "").isEmpty)
        try #require(
            try HTTPAppFixture.requireLANDevice(WendyE2EEnvironment.deviceAddress) == fixture.device
        )
        try #require(!fixture.resource.contains("/") && !fixture.resource.isEmpty)
        let org = try #require(
            env["RANCH_ORGANIZATION_ROOT"],
            "Provide the canonical reservations root"
        )
        let claim = try String(
            contentsOfFile: org + "/reservations/" + fixture.resource,
            encoding: .utf8
        )
        try #require(claim.split(separator: "\n").contains(Substring("holder: " + fixture.holder)))
        let until = try #require(claim.split(separator: "\n").first { $0.hasPrefix("until: ") })
        let dateText = String(until.dropFirst(7))
        let parser = ISO8601DateFormatter()
        parser.formatOptions = [.withInternetDateTime]
        let expiry =
            parser.date(from: dateText)
            ?? parser.date(from: dateText.replacingOccurrences(of: "Z", with: ":00Z"))
        try #require(try #require(expiry, "Reservation needs an ISO8601 until time") > Date())
        try #require(
            fixture.recoveryDirectory.hasPrefix("/")
                && URL(fileURLWithPath: fixture.recoveryDirectory).lastPathComponent.hasPrefix(
                    "auth-modes-"
                )
        )
        return fixture
    }

    func expect(
        _ cli: WendyE2ESession,
        role: String = "owner",
        contains: String,
        _ args: String
    ) async throws {
        try await cli.sh("\(command(role)) \(args)") { result in
            try #require(result.status.isSuccess)
            #expect(result.stdout.contains(contains))
        }
    }

    func refuse(
        _ cli: WendyE2ESession,
        role: String,
        diagnostic: String,
        _ args: String
    ) async throws {
        try await cli.sh("\(command(role)) \(args)") { result in
            #expect(result.status.isFailure)
            #expect(
                result.stderr.contains(diagnostic),
                "Transport errors do not establish authorization"
            )
        }
    }

    func wait(
        _ cli: WendyE2ESession,
        role: String = "owner",
        shape: String,
        keyless: String? = nil
    ) async throws {
        let expectedRole = shape == "Closed" && role == "owner" ? "owner" : nil
        for attempt in 0..<30 {
            let result = try await cli.sh("\(command(role)) device access") { $0 }
            if result.status.isSuccess && result.stdout.contains("Access: " + shape)
                && (keyless == nil || result.stdout.contains("Keyless apps: " + keyless!))
                && (expectedRole == nil || result.stdout.contains("Your role: " + expectedRole!))
            {
                return
            }
            if attempt < 29 { try await cli.sh("sleep 1") }
        }
        Issue.record("Target did not settle to \(shape) for \(role)")
        throw ReadinessDeadline()
    }
    struct ReadinessDeadline: Error {}

    func add(_ cli: WendyE2ESession, role: String, computer: String? = nil) async throws {
        let computer = computer ?? role
        try await cli.sh(
            "\(command(computer)) auth local-key show > \(AuthModesFixture.quote(config(computer) + ".public"))"
        )
        try await expect(
            cli,
            contains: "as \(role)",
            "device keys add \(AuthModesFixture.quote(config(computer) + ".public")) --role \(role) --label \(role)-fixture"
        )
        try await expect(cli, role: computer, contains: "Your role: " + role, "device access")
    }

    func waitForApps(
        _ cli: WendyE2ESession,
        role: String,
        allowed: Bool,
        verifyTarget: @Sendable () async throws -> Void = {}
    ) async throws {
        try await AuthModesReadiness.wait(
            cli,
            device: device,
            configuration: URL(fileURLWithPath: config(role)),
            allowed: allowed,
            verifyTarget: verifyTarget
        )
    }

    /// Shared A09 entry. A private target supplies its normal restart callback;
    /// a booked board relies on its existing supervisor after owner removal.
    func revokeOperatorAppStream(
        _ cli: WendyE2ESession,
        app: String,
        artifacts: URL,
        ownerRole: String = "owner",
        operatorRole: String = "operator",
        verifyTarget: @Sendable () async throws -> Void = {},
        afterRemoval: @Sendable () async throws -> Void = {}
    ) async throws {
        let root = URL(fileURLWithPath: recoveryDirectory)
        let owner = try await AuthModesComputer.existing(
            cli: cli,
            root: root,
            name: ownerRole,
            address: device
        )
        let operatorKey = try await AuthModesComputer.existing(
            cli: cli,
            root: root,
            name: operatorRole,
            address: device
        )
        try await AuthModesStreamRevocation.run(
            owner: owner,
            operatorKey: operatorKey,
            evidence: .app(app),
            artifacts: artifacts,
            commandTimeoutSeconds: 30,
            verifyTarget: verifyTarget,
            afterRemoval: afterRemoval
        )
    }

    func observeTXT(_ cli: WendyE2ESession, shape: String) async throws {
        try #require(authModesDiscoverySupported)
        let instance = try #require(
            mdnsInstance,
            "Provide the selected target's exact DNS-SD instance"
        )
        try #require(device.hasSuffix(".local"))
        let observer = AuthModesFixture.root + "/.github/ci-tests/auth-modes/observe_txt.py"
        try await cli.sh(
            "python3 \(AuthModesFixture.quote(observer)) --instance \(AuthModesFixture.quote(instance)) --host \(AuthModesFixture.quote(device)) --shape \(AuthModesFixture.quote(shape))"
        )
    }

    enum JournalFailure: Error {
        case localCLIRequired, privateDirectoryRequired, invalidObject, bindingMismatch, missingApps
    }

    /// These journals live beside the local CLI's private credentials. This is
    /// atomic file replacement, not a lock for concurrent read/modify/write.
    private func journalRoot(_ cli: WendyE2ESession) throws -> URL {
        guard cli.machine.isLocal, cli.machine.os != .windows else {
            throw JournalFailure.localCLIRequired
        }
        guard recoveryDirectory.hasPrefix("/") else {
            throw JournalFailure.privateDirectoryRequired
        }
        let root = URL(fileURLWithPath: recoveryDirectory)
        let attributes = try FileManager.default.attributesOfItem(atPath: root.path)
        guard attributes[.type] as? FileAttributeType == .typeDirectory,
            (attributes[.posixPermissions] as? NSNumber)?.intValue == 0o700
        else { throw JournalFailure.privateDirectoryRequired }
        return root
    }

    private func readJournalObject(_ path: URL) throws -> [String: Any] {
        try journalObject(Data(contentsOf: path))
    }

    private func journalObject(_ data: Data) throws -> [String: Any] {
        guard let text = String(data: data, encoding: .utf8),
            let object = try AuthModesJSON.object(text) as? [String: Any]
        else { throw JournalFailure.invalidObject }
        guard object["device"] as? String == device,
            object["resource"] as? String == resource
        else { throw JournalFailure.bindingMismatch }
        return object
    }

    private func writeJournal(_ object: [String: Any], at path: URL) throws {
        let data = try JSONSerialization.data(withJSONObject: object)
        try data.write(to: path, options: .atomic)
        try FileManager.default.setAttributes([.posixPermissions: 0o600], ofItemAtPath: path.path)
    }

    func initializeJournal(_ cli: WendyE2ESession) async throws {
        let root = try journalRoot(cli)
        var object = try readJournalObject(root.appendingPathComponent("initial.json"))
        object["apps"] = [String]()
        object["name"] =
            "auth-modes-"
            + UUID().uuidString
            .replacingOccurrences(of: "-", with: "").lowercased().prefix(12)
        try writeJournal(object, at: root.appendingPathComponent("journal.json"))
    }

    func recordApp(_ cli: WendyE2ESession, name: String) async throws {
        let path = try journalRoot(cli).appendingPathComponent("journal.json")
        var object = try readJournalObject(path)
        guard var apps = object["apps"] as? [Any] else { throw JournalFailure.missingApps }
        apps.append(name)
        object["apps"] = apps
        try writeJournal(object, at: path)
    }

    func run(
        authenticated: Bool = false,
        observeDiscovery: Bool = false,
        filePath: String = #filePath,
        function: String = #function,
        line: Int = #line,
        _ body: @Sendable (Self, WendyE2ESession, WendyE2ESession) async throws -> Void
    ) async throws {
        let fixture = self
        let scenario = CLIAndAgentScenario(after: { cli, _ in
            try await fixture.cleanup(cli)
            try await cli.sh(
                #"rm -f "$WENDY_CONFIG_DIR/local-operator-key.pem" "$WENDY_CONFIG_DIR/config.json""#
            )
        })
        try await scenario.run(
            authenticated: authenticated,
            filePath: filePath,
            function: function,
            line: line
        ) { cli, agent in
            if authenticated {
                try #require(
                    WendyE2EEnvironment.cliAuthConfigPath != nil,
                    "Use the dedicated --cli-auth-config fixture"
                )
                let endpoint = try #require(cloudGRPC)
                let tenantID = try #require(tenant)
                try #require(disposableEnrollment && endpoint.hasSuffix(":443"))
                try AuthModesInstalledConfig.validate(cli, endpoint: endpoint, tenant: tenantID)
                print("Dedicated Cloud endpoint and operator tenant verified; credentials omitted")
            }
            // Reconcile a preceding interrupted booking before creating fresh keys.
            try await cleanup(cli)
            try await cli.sh("\(command("observer")) device access") { result in
                try #require(
                    result.status.isSuccess && result.stdout.contains("Access: Open"),
                    "Pool baseline must be independently Open"
                )
            }
            if observeDiscovery { try await observeTXT(cli, shape: "open") }
            try await cli.sh("wendy auth local-key show > owner.public")
            let journal: [String: String] = ["device": device, "resource": resource]
            let data = try JSONSerialization.data(withJSONObject: journal)
            let setup = """
                set -eu
                mkdir -p \(AuthModesFixture.quote(owner))
                chmod 700 \(AuthModesFixture.quote(recoveryDirectory)) \(AuthModesFixture.quote(owner))
                cp "$WENDY_CONFIG_DIR/local-operator-key.pem" \(AuthModesFixture.quote(owner + "/local-operator-key.pem"))
                if [ -f "$WENDY_CONFIG_DIR/config.json" ]; then
                  cp "$WENDY_CONFIG_DIR/config.json" \(AuthModesFixture.quote(owner + "/config.json"))
                fi
                chmod 600 \(AuthModesFixture.quote(owner))/*
                printf '%s' \(AuthModesFixture.quote(String(decoding: data, as: UTF8.self))) > \(AuthModesFixture.quote(recoveryDirectory + "/initial.json"))
                """
            try await cli.sh(setup)
            try await cli.sh(
                "\(command(json: true)) device apps list > \(AuthModesFixture.quote(recoveryDirectory + "/baseline-apps.json"))"
            )
            try await initializeJournal(cli)
            try await expect(cli, contains: "Closed.", "device access close --yes")
            try await wait(cli, shape: "Closed", keyless: "off")
            try await expect(cli, contains: "Your role: owner", "device access")
            if observeDiscovery { try await observeTXT(cli, shape: "closed") }
            try await add(cli, role: "operator")
            try await add(cli, role: "viewer")
            try await add(cli, role: "owner", computer: "recovery-owner")
            try await body(self, cli, agent)
        }
    }

    enum CleanupPreflightFailure: Error { case localCLIRequired, invalidSavedState }

    /// Read only the recovery copy. A missing journal is a no-op, including
    /// before the recovery directory exists. Return the exact checked bytes.
    func cleanupJournal(_ cli: WendyE2ESession) throws -> Data? {
        guard cli.machine.isLocal, cli.machine.os != .windows, recoveryDirectory.hasPrefix("/")
        else { throw CleanupPreflightFailure.localCLIRequired }
        let root = URL(fileURLWithPath: recoveryDirectory)
        let path = root.appendingPathComponent("journal.json")
        let data: Data
        #if os(macOS) || os(Linux)
            let descriptor = open(path.path, O_RDONLY | O_CLOEXEC)
            guard descriptor >= 0 else {
                // No exists/access probe: distinguish a missing path from an
                // unreadable retained file using this actual read-only open.
                let code = errno
                if code == ENOENT || code == ENOTDIR { return nil }
                throw CleanupPreflightFailure.invalidSavedState
            }
            let handle = FileHandle(fileDescriptor: descriptor, closeOnDealloc: true)
            defer {
                do { try handle.close() } catch {
                    Issue.record("Recovery journal descriptor close failed")
                }
            }
            do { data = try handle.readToEnd() ?? Data() } catch {
                throw CleanupPreflightFailure.invalidSavedState
            }
        #else
            throw CleanupPreflightFailure.localCLIRequired
        #endif
        do {
            let journal = try journalObject(data)
            if Self.pythonTruthy(journal["cloudMayExist"]) {
                guard let endpoint = cloudGRPC, !endpoint.isEmpty else {
                    throw CleanupPreflightFailure.invalidSavedState
                }
                try AuthModesInstalledConfig.validate(
                    Data(contentsOf: root.appendingPathComponent("owner/config.json")),
                    endpoint: endpoint,
                    tenant: tenant ?? ""
                )
            }
            return data
        } catch { throw CleanupPreflightFailure.invalidSavedState }
    }

    // Preserve json.loads + dict.get truthiness, including the string "false".
    private static func pythonTruthy(_ value: Any?) -> Bool {
        guard let value, !(value is NSNull) else { return false }
        if let text = value as? String { return !text.isEmpty }
        if let array = value as? [Any] { return !array.isEmpty }
        if let object = value as? [String: Any] { return !object.isEmpty }
        if let number = value as? NSNumber { return number.doubleValue != 0 }
        return true
    }

    /// Runs after thrown assertions and on the next acquisition after cancellation.
    /// Checked bytes travel through the owned private stdin pipe, leaving no
    /// additional recovery document behind after an interrupted handoff.
    func cleanup(_ cli: WendyE2ESession) async throws {
        guard let journal = try cleanupJournal(cli) else { return }
        let script = """
            import json, os, subprocess, time, sys
            from pathlib import Path
            root=Path(\(String(reflecting: recoveryDirectory)))
            p=root/'journal.json'
            j=json.loads(sys.stdin.buffer.read().decode('utf-8'))
            env=dict(os.environ,WENDY_CONFIG_DIR=str(root/'owner'),WENDY_RUN_NO_CLOUD_FALLBACK='1')
            def call(args,check=True,observer=False,attempt=0):
                e=env.copy()
                if observer: e['WENDY_CONFIG_DIR']=str(root/('cleanup-observer-'+str(attempt)))
                r=subprocess.run(['wendy','--json=false','--device',j['device'],*args],env=e,text=True,stdout=subprocess.PIPE,stderr=subprocess.PIPE,timeout=30)
                if check and r.returncode: raise RuntimeError('cleanup failed: '+str(args)+' (exit '+str(r.returncode)+')')
                return r
            cloud=\(cloudGRPC.map { String(reflecting: $0) } ?? "None")
            if j.get('cloudMayExist'):
                catalog=json.loads(call(['--json','cloud','discover','--all','--cloud-grpc',cloud]).stdout)
                assets=[x for x in catalog if x['name']==j['name']]
                assert len(assets)<=1
                if assets:
                    import uuid
                    exact=assets[0]['id']; uuid.UUID(exact)
                    assert not j.get('asset') or j['asset']==exact, 'exact asset identity changed'
                    # The public read-only command binds the authenticated device
                    # principal, installed leaf, tenant, endpoint and exact asset.
                    checked=json.loads(call(['--json','device','unenroll','--check','--asset-id',exact,'--cloud-grpc',cloud]).stdout)
                    assert checked['cloudBindingVerified'] is True and checked['assetDeleted'] is False
                    assert checked['principal'].startswith('spiffe://wendy.sh/tenant/'+\(tenant.map { String(reflecting: $0) } ?? "''")+'/device/')
                    j['asset']=exact
                    q=p.with_suffix('.next'); q.write_text(json.dumps(j)); os.replace(q,p)
                    call(['device','unenroll','--yes','--asset-id',assets[0]['id'],'--cloud-grpc',cloud])
                    call(['device','unpin',j['device']])
                elif j.get('asset'):
                    # Exact retained deletion evidence reconciles an interrupted reset.
                    call(['device','unenroll','--yes','--asset-id',j['asset'],'--cloud-grpc',cloud])
                    call(['device','unpin',j['device']])
                else:
                    assert not j.get('enrollSucceeded'), 'enrollment succeeded without a catalog identity'
            # An independently observed Open transition can outlive a stale
            # owner pin (WDY-4393). Only that observation permits exact unpinning.
            observed=call(['device','access'],False,True,attempt='initial-'+__import__('uuid').uuid4().hex)
            if observed.returncode==0 and 'Access: Open' in observed.stdout:
                call(['device','unpin',j['device']])
            state=None
            for _ in range(30):
                r=call(['device','access'],check=False)
                if r.returncode==0: state=r.stdout; break
                time.sleep(1)
            assert state is not None, 'owner did not recover; retain journal and keys'
            for app in j['apps']:
                import uuid
                assert app.startswith('e2e-'); uuid.UUID(app[4:])
                apps=json.loads(call(['--json','device','apps','list']).stdout)
                if any(x['name']==app for x in apps): call(['device','apps','remove',app,'--force'])
            if 'Access: Closed' in state: call(['device','access','open','--yes'])
            elif 'Access: Open' not in state: raise RuntimeError('cleanup requires Cloud-owned unenrollment')
            for _ in range(30):
                r=call(['device','access'],False,True,attempt=_)
                if r.returncode==0 and 'Access: Open' in r.stdout: break
                time.sleep(1)
            else: raise RuntimeError('Open baseline not independently observed')
            call(['device','unpin',j['device']])
            assert 'Access: Open' in call(['device','access']).stdout
            after=json.loads(call(['--json','device','apps','list']).stdout)
            before=json.loads((root/'baseline-apps.json').read_text())
            def inventory(xs): return sorted((x['name'],x.get('runningState'),x.get('version'),x.get('httpPort')) for x in xs)
            assert inventory(after)==inventory(before), 'baseline app inventory changed'
            if j.get('cloudMayExist'):
                assert not any(x['name']==j['name'] for x in json.loads(call(['--json','cloud','discover','--all','--cloud-grpc',cloud]).stdout))
            """
        // Preserve the driver's 30-second per-product-call limits. The existing
        // runner's default overall limit also bounds this owned continuation.
        #if os(macOS) || os(Linux)
            try await completeCleanup(cli) {
                let observation = try await Self.handoffCleanupInput(
                    journal,
                    cli: cli,
                    executable: "/usr/bin/env",
                    arguments: ["python3", "-c", script],
                    timeoutSeconds: 5400
                )
                guard observation.exit.isSuccess else {
                    throw CleanupContinuationFailure(
                        code: observation.exit.code,
                        signal: observation.exit.signal,
                        timedOut: observation.exit.timedOut
                    )
                }
            }
            print(
                "Auth Modes cleanup verified: Open, owned apps absent, baseline inventory restored, exact Cloud name absent"
            )
        #else
            throw CleanupPreflightFailure.localCLIRequired
        #endif
    }
    /// The local suffix runs only after a successful, uncancelled continuation.
    /// Inert file controls exercise this same boundary without live operations.
    func completeCleanup(
        _ cli: WendyE2ESession,
        after continuation: @Sendable () async throws -> Void
    ) async throws {
        try Task.checkCancellation()
        try await continuation()
        try Task.checkCancellation()
        #if os(macOS) || os(Linux)
            let root = try journalRoot(cli)
            let descriptor = open(root.path, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC)
            guard descriptor >= 0 else { throw CleanupRetirementFailure.fileOperation }
            defer { if close(descriptor) != 0 { Issue.record("Recovery directory close failed") } }
            var rootInfo = stat()
            guard fstat(descriptor, &rootInfo) == 0, rootInfo.st_mode & 0o777 == 0o700 else {
                throw CleanupRetirementFailure.fileOperation
            }
            let fixed = [
                "owner", "operator", "viewer", "stranger", "observer", "recovery-owner",
                "local-owner-only", "open-origin-observer",
            ]
            var observers = [String]()
            let listingDescriptor = fcntl(descriptor, F_DUPFD_CLOEXEC, 0)
            guard listingDescriptor >= 0 else { throw CleanupRetirementFailure.fileOperation }
            guard let listing = fdopendir(listingDescriptor) else {
                _ = close(listingDescriptor)
                throw CleanupRetirementFailure.fileOperation
            }
            defer { if closedir(listing) != 0 { Issue.record("Recovery listing close failed") } }
            // Enumeration, opens and unlinks all use this same held tree.
            while true {
                errno = 0
                guard let entry = readdir(listing) else {
                    guard errno == 0 else { throw CleanupRetirementFailure.fileOperation }
                    break
                }
                let bytes = withUnsafeBytes(of: entry.pointee.d_name) {
                    Array($0.prefix { $0 != 0 })
                }
                guard let name = String(bytes: bytes, encoding: .utf8) else {
                    throw CleanupRetirementFailure.fileOperation
                }
                guard name.hasPrefix("cleanup-observer-") else { continue }
                var info = stat()
                guard fstatat(descriptor, name, &info, AT_SYMLINK_NOFOLLOW) == 0 else {
                    throw CleanupRetirementFailure.fileOperation
                }
                let type = info.st_mode & mode_t(S_IFMT)
                guard type != mode_t(S_IFLNK) else {
                    throw CleanupRetirementFailure.symlinkDirectory
                }
                if type == mode_t(S_IFDIR) { observers.append(name) }
            }
            for role in fixed {
                var info = stat()
                if fstatat(descriptor, role, &info, AT_SYMLINK_NOFOLLOW) != 0 {
                    if errno == ENOENT { continue }
                    throw CleanupRetirementFailure.fileOperation
                }
                guard info.st_mode & mode_t(S_IFMT) != mode_t(S_IFLNK) else {
                    throw CleanupRetirementFailure.symlinkDirectory
                }
            }
            for role in fixed + observers {
                try Task.checkCancellation()
                let directory = openat(
                    descriptor,
                    role,
                    O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC
                )
                if directory < 0 {
                    if errno == ENOENT { continue }
                    throw CleanupRetirementFailure.fileOperation
                }
                defer {
                    if close(directory) != 0 {
                        Issue.record("Recovery role directory close failed")
                    }
                }
                for name in ["local-operator-key.pem", "config.json"] {
                    try Task.checkCancellation()
                    if unlinkat(directory, name, 0) != 0 && errno != ENOENT {
                        throw CleanupRetirementFailure.fileOperation
                    }
                }
            }
            try Task.checkCancellation()
            guard unlinkat(descriptor, "journal.json", 0) == 0 else {
                throw CleanupRetirementFailure.fileOperation
            }
        #else
            throw CleanupPreflightFailure.localCLIRequired
        #endif
    }
    enum CleanupRetirementFailure: Error { case fileOperation, symlinkDirectory }

    private struct CleanupContinuationFailure: Error {
        let code: Int32
        let signal: Int32
        let timedOut: Bool
    }

    #if os(macOS) || os(Linux)
        /// One private stdin handoff, shared with the inert consumer control.
        /// The caller checks the exit; raw streams stay in memory and out of errors.
        static func handoffCleanupInput(
            _ journal: Data,
            cli: WendyE2ESession,
            executable: String,
            arguments: [String] = [],
            timeoutSeconds: Double
        ) async throws -> (exit: WendyE2EProcessExit, stdout: Data, stderr: Data) {
            try await cli.withProcess(
                executable: executable,
                arguments: arguments,
                mode: .pipes,
                timeoutSeconds: timeoutSeconds,
                recording: .privateCommand
            ) { process in
                let deadline = ContinuousClock.now.advanced(by: .seconds(timeoutSeconds))
                try await process.write(Array(journal), deadline: deadline)
                try await process.closeStdin()
                let exit = try await process.wait(deadline: deadline)
                return (
                    exit, Data(try await process.stdoutSnapshot()),
                    Data(try await process.stderrSnapshot())
                )
            }
        }
    #endif
}
