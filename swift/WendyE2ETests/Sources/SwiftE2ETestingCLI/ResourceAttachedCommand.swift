#if os(macOS) || os(Linux)
    import ArgumentParser
    import CoreFoundation
    import Foundation
    import WendyE2ETesting
    import WendyE2EWorkspace
    #if os(macOS)
        import Darwin
    #else
        import Glibc
        #if canImport(CDispatch)
            import CDispatch
        #endif
    #endif

    /// A target-side receipt directory for one attached run. The coordinator pins
    /// its identity before dispatch and the supervisor's leader PID before recovery.
    struct ResourceAttachedCommand {
        enum Step: String { case acquire, launch, started, collect, recover }

        let directory: URL
        let selector: String
        let project: ResourceProjectFiles
        let addresses: [String]
        let operation: [String]

        func perform(_ step: Step, binding: [String]) async throws {
            try authorize()
            let count =
                switch step {
                case .acquire: 0
                case .launch, .started: 1
                case .collect, .recover: 2
                }
            guard binding.count == count else { throw WorkspaceFileError.unsafePath }
            if step == .acquire {
                guard mkdir(directory.path, 0o700) == 0 else {
                    throw WorkspaceFileError.alreadyExists
                }
            }
            let fd = open(directory.path, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC)
            guard fd >= 0 else { throw WorkspaceFileError.unsafePath }
            defer { _ = close(fd) }
            var st = stat()
            guard fstat(fd, &st) == 0, st.st_uid == geteuid(), st.st_mode & 0o777 == 0o700
            else { throw WorkspaceFileError.unsafePath }
            try verifyNamedDirectory(st)
            let identity = "\(st.st_dev):\(st.st_ino)"
            if step == .acquire {
                try create("operation", bytes: JSONEncoder().encode(operation), fd: fd)
                print(identity)
                return
            }
            guard binding.first == identity,
                try JSONDecoder().decode([String].self, from: read("operation", fd: fd))
                    == operation
            else { throw WorkspaceFileError.unsafePath }

            switch step {
            case .acquire: break
            case .launch:
                try launch(fd, held: st)
            case .started:
                let pid: Int32 = try await waitFor("started", fd: fd)
                guard pid > 1 else { throw WorkspaceFileError.invalidSource }
                var receipt = stat()
                let absent = fstatat(fd, "exit", &receipt, AT_SYMLINK_NOFOLLOW) == -1
                guard !absent || errno == ENOENT else { throw WorkspaceFileError.io }
                let live = absent && kill(-pid, 0) == 0
                if !live {
                    let exit: WendyOwnedExit = try await waitFor("exit", fd: fd)
                    guard exit.pid == pid else { throw WorkspaceFileError.unsafePath }
                }
                print("\(live ? "live" : "ended"):\(pid)")
            case .collect, .recover:
                guard let pid = Int32(binding[1]), pid > 1,
                    try read("started", fd: fd) == Data(String(pid).utf8)
                else { throw WorkspaceFileError.unsafePath }
                try checkFailure(fd)
                if step == .recover {
                    // This is a private supervisor control, never a signal to a guessed PID.
                    let cancel = openat(
                        fd,
                        "cancel",
                        O_WRONLY | O_CREAT | O_EXCL | O_NOFOLLOW,
                        0o600
                    )
                    if cancel >= 0 {
                        _ = close(cancel)
                    } else {
                        guard errno == EEXIST, try read("cancel", fd: fd).isEmpty
                        else { throw WorkspaceFileError.unsafePath }
                    }
                }
                let exit: WendyOwnedExit = try await waitFor("exit", fd: fd)
                try authorize()
                try verifyNamedDirectory(st)
                try checkFailure(fd)
                guard exit.pid == pid,
                    (exit.signal == 0 && (0...255).contains(exit.code))
                        || (exit.code == -1 && (1..<128).contains(exit.signal)),
                    kill(-pid, 0) == -1, errno == ESRCH
                else { throw WorkspaceFileError.unsafePath }
                try stream("stdout", fd: fd, to: .standardOutput)
                try stream("stderr", fd: fd, to: .standardError)
                var cancel = stat()
                let uncancelled = fstatat(fd, "cancel", &cancel, AT_SYMLINK_NOFOLLOW) == -1
                guard !uncancelled || errno == ENOENT else { throw WorkspaceFileError.io }
                let success = uncancelled && !exit.timedOut && exit.code == 0 && exit.signal == 0
                if !success {
                    let reason =
                        exit.timedOut
                        ? "timed out after 240 seconds" : "exit \(exit.code), signal \(exit.signal)"
                    FileHandle.standardError.write(Data("\nAttached Wendy: \(reason)\n".utf8))
                }
                FileHandle.standardError.write(
                    Data("\n\(directory.lastPathComponent)=drained\n".utf8)
                )
                if !success && step != .recover { throw ExitCode.failure }
            }
        }

        private func authorize() throws {
            guard try project.perform(.authorize, expectedAddresses: addresses) == "owned" else {
                throw ValidationError(
                    "The attached run requires its original resource owner and target"
                )
            }
        }

        private func verifyNamedDirectory(_ held: stat) throws {
            var named = stat()
            guard lstat(directory.path, &named) == 0, named.st_dev == held.st_dev,
                named.st_ino == held.st_ino, named.st_mode == held.st_mode
            else { throw WorkspaceFileError.unsafePath }
        }

        private func launch(_ fd: Int32, held: stat) throws {
            let runner = try WendyE2ESession.processRunnerPath()
            let prefix = directory.deletingLastPathComponent().appendingPathComponent("project")
                .path
            let request = WendyLiveRequest(
                arguments: [
                    "/usr/bin/env", "WENDY_RUN_NO_CLOUD_FALLBACK=1", "NO_COLOR=1", "wendy",
                    "run", "--device", selector, "--prefix", prefix, "--no-restart",
                    "--skip-cloud-registration",
                ],
                timeoutSeconds: 240,
                terminationGraceSeconds: 2,
                controllingTTY: false
            )
            let out = openat(
                fd,
                "stdout",
                O_WRONLY | O_NOFOLLOW | O_CREAT | O_EXCL | O_CLOEXEC,
                0o600
            )
            guard out >= 0 else { throw WorkspaceFileError.alreadyExists }
            defer { _ = close(out) }
            let err = openat(
                fd,
                "stderr",
                O_WRONLY | O_NOFOLLOW | O_CREAT | O_EXCL | O_CLOEXEC,
                0o600
            )
            guard err >= 0 else { throw WorkspaceFileError.unsafePath }
            defer { _ = close(err) }
            let input = open("/dev/null", O_RDONLY | O_CLOEXEC)
            guard input >= 0 else { throw WorkspaceFileError.io }
            defer { _ = close(input) }
            try create("request.json", bytes: JSONEncoder().encode(request), fd: fd)
            try authorize()
            try verifyNamedDirectory(held)
            guard dup2(input, STDIN_FILENO) >= 0, dup2(out, STDOUT_FILENO) >= 0,
                dup2(err, STDERR_FILENO) >= 0
            else { throw WorkspaceFileError.io }
            var argv = [strdup(runner), strdup("--live"), strdup(directory.path), nil]
            defer { for item in argv { free(item) } }
            guard argv.dropLast().allSatisfy({ $0 != nil }) else { throw WorkspaceFileError.io }
            execv(runner, &argv)
            throw WorkspaceFileError.io
        }

        private func create(_ name: String, bytes: Data, fd: Int32) throws {
            let item = openat(fd, name, O_WRONLY | O_NOFOLLOW | O_CREAT | O_EXCL | O_CLOEXEC, 0o600)
            guard item >= 0 else { throw WorkspaceFileError.unsafePath }
            let file = FileHandle(fileDescriptor: item, closeOnDealloc: true)
            try file.write(contentsOf: bytes)
            try file.close()
        }

        private func checkFailure(_ fd: Int32) throws {
            var st = stat()
            guard fstatat(fd, "failure", &st, AT_SYMLINK_NOFOLLOW) == -1, errno == ENOENT
            else { throw ValidationError("The attached supervisor reported failure") }
        }

        private func read(_ name: String, fd: Int32) throws -> Data {
            var bytes = Data()
            try stream(name, fd: fd, limit: 8192) { bytes.append($0) }
            return bytes
        }

        private func stream(_ name: String, fd: Int32, to target: FileHandle) throws {
            try stream(name, fd: fd, limit: .max) { try target.write(contentsOf: $0) }
        }

        private func stream(
            _ name: String,
            fd: Int32,
            limit: Int64,
            consume: (Data) throws -> Void
        ) throws {
            let file = openat(fd, name, O_RDONLY | O_NOFOLLOW | O_NONBLOCK | O_CLOEXEC)
            guard file >= 0 else { throw WorkspaceFileError.unsafePath }
            defer { _ = close(file) }
            var st = stat()
            guard fstat(file, &st) == 0, st.st_nlink == 1, st.st_uid == geteuid()
            else { throw WorkspaceFileError.unsafePath }
            _ = try WorkspaceFile.read(file, limit: limit, consume: consume)
        }

        private func waitFor<T: Decodable>(_ name: String, fd: Int32) async throws -> T {
            let deadline = ContinuousClock.now.advanced(by: .seconds(7))
            while true {
                try checkFailure(fd)
                var st = stat()
                if fstatat(fd, name, &st, AT_SYMLINK_NOFOLLOW) == 0 {
                    let bytes = try read(name, fd: fd)
                    guard FixtureJSONSyntax.problem(in: bytes) == nil else {
                        throw WorkspaceFileError.invalidJSON
                    }
                    if name == "exit" {
                        // Codable also accepts integral floating-point values in Int fields.
                        guard
                            let exit = try JSONSerialization.jsonObject(with: bytes)
                                as? [String: Any],
                            ["pid", "code", "signal"].allSatisfy({ key in
                                guard let number = exit[key] as? NSNumber else { return false }
                                return CFGetTypeID(number) != CFBooleanGetTypeID()
                                    && !["d", "f"].contains(String(cString: number.objCType))
                            })
                        else { throw WorkspaceFileError.invalidJSON }
                    } else if name == "started" {
                        guard let pid = Int32(String(decoding: bytes, as: UTF8.self)),
                            bytes == Data(String(pid).utf8)
                        else { throw WorkspaceFileError.invalidSource }
                    }
                    return try JSONDecoder().decode(T.self, from: bytes)
                }
                guard errno == ENOENT, ContinuousClock.now < deadline else {
                    throw WorkspaceFileError.unsafePath
                }
                try await Task.sleep(for: .milliseconds(50))
            }
        }
    }
#endif
