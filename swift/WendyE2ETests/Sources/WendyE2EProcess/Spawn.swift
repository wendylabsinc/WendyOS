#if os(Linux) || os(macOS)
    import Foundation
    #if os(Linux)
        import Glibc
    #else
        import Darwin
    #endif

    private func withCStrings<T>(
        _ strings: [String],
        _ body: (UnsafeMutablePointer<UnsafeMutablePointer<CChar>?>) throws -> T
    ) throws -> T {
        var values = strings.map { strdup($0) }
        defer { for value in values { free(value) } }
        guard values.allSatisfy({ $0 != nil }) else { throw SupervisionFailure() }
        values.append(nil)
        return try values.withUnsafeMutableBufferPointer { try body($0.baseAddress!) }
    }

    // This short-lived exec boundary runs after session setup. Splitting argv
    // by a count keeps an executable containing "=" distinct from an assignment.
    func execWithEnvironment(_ arguments: ArraySlice<String>) throws -> Never {
        guard let first = arguments.first, let count = Int(first), count >= 0,
            count < arguments.count - 1
        else { throw SupervisionFailure() }
        let rest = arguments.dropFirst()
        // Bare keys select values after the session bootstrap has expanded its
        // environment (notably PATH). Explicit key=value entries still replace
        // values literally. Capture both before clearing the inherited context.
        let inherited = ProcessInfo.processInfo.environment
        let entries = rest.prefix(count).map { entry -> (String, String) in
            if let equal = entry.firstIndex(of: "=") {
                return (String(entry[..<equal]), String(entry[entry.index(after: equal)...]))
            }
            return (entry, inherited[entry] ?? "")
        }
        for key in ProcessInfo.processInfo.environment.keys {
            guard unsetenv(key) == 0 else { throw SupervisionFailure() }
        }
        for (key, value) in entries {
            guard !key.isEmpty, setenv(key, value, 1) == 0
            else { throw SupervisionFailure() }
        }
        let argv = Array(rest.dropFirst(count))
        try withCStrings(argv) { values -> Never in
            _ = execvp(argv[0], values)
            let failure = errno
            FileHandle.standardError.write(Data((String(cString: strerror(failure)) + "\n").utf8))
            exit(failure == ENOENT ? 127 : 126)
        }
    }

    func spawnGroup(_ arguments: [String], stdout: Int32, stderr: Int32) throws -> pid_t {
        #if os(macOS)
            var attr: posix_spawnattr_t?
            var actions: posix_spawn_file_actions_t?
        #else
            var attr = posix_spawnattr_t()
            var actions = posix_spawn_file_actions_t()
        #endif
        guard posix_spawnattr_init(&attr) == 0 else { throw SupervisionFailure() }
        defer { posix_spawnattr_destroy(&attr) }
        guard posix_spawn_file_actions_init(&actions) == 0 else { throw SupervisionFailure() }
        defer { posix_spawn_file_actions_destroy(&actions) }
        var empty = sigset_t()
        var defaults = sigset_t()
        sigemptyset(&empty)
        sigemptyset(&defaults)
        for sig in [SIGPIPE, SIGINT, SIGTERM] { sigaddset(&defaults, sig) }
        guard posix_spawnattr_setsigmask(&attr, &empty) == 0,
            posix_spawnattr_setsigdefault(&attr, &defaults) == 0,
            posix_spawnattr_setpgroup(&attr, 0) == 0,
            posix_spawnattr_setflags(
                &attr,
                Int16(POSIX_SPAWN_SETPGROUP | POSIX_SPAWN_SETSIGDEF | POSIX_SPAWN_SETSIGMASK)
            ) == 0,
            posix_spawn_file_actions_addopen(&actions, STDIN_FILENO, "/dev/null", O_RDONLY, 0) == 0,
            posix_spawn_file_actions_adddup2(&actions, stdout, STDOUT_FILENO) == 0,
            posix_spawn_file_actions_adddup2(&actions, stderr, STDERR_FILENO) == 0
        else { throw SupervisionFailure() }
        var pid: pid_t = -1
        let environment = ProcessInfo.processInfo.environment.map { "\($0.key)=\($0.value)" }
        let status = try withCStrings(arguments) { argv in
            try withCStrings(environment) { envp in
                posix_spawn(&pid, "/bin/sh", &actions, &attr, argv, envp)
            }
        }
        guard status == 0 else { throw SupervisionFailure() }
        return pid
    }

    /// Drain both streams alongside the deadline without storing raw command output on disk.
    final class OutputRelay {
        let pipe = Pipe()
        let destination: Int32
        var writer: Int32 { pipe.fileHandleForWriting.fileDescriptor }
        private(set) var failed = false
        private var buffer = [UInt8](repeating: 0, count: 65536)

        init(destination: Int32) throws {
            self.destination = destination
            let fd = pipe.fileHandleForReading.fileDescriptor
            guard fcntl(fd, F_SETFL, O_NONBLOCK) == 0,
                fcntl(fd, F_SETFD, FD_CLOEXEC) == 0, fcntl(writer, F_SETFD, FD_CLOEXEC) == 0
            else { throw SupervisionFailure() }
        }

        func closeWriter() throws { try pipe.fileHandleForWriting.close() }

        func forwardAvailable() {
            // Bound each turn so a busy writer cannot starve the other stream or deadline.
            for _ in 0..<16 {
                let count = read(pipe.fileHandleForReading.fileDescriptor, &buffer, buffer.count)
                if count == 0 { return }
                if count < 0 {
                    if errno == EINTR { continue }
                    if errno != EAGAIN && errno != EWOULDBLOCK { failed = true }
                    return
                }
                buffer.withUnsafeBytes { bytes in
                    var offset = 0
                    while offset < count {
                        let written = write(
                            destination,
                            bytes.baseAddress! + offset,
                            count - offset
                        )
                        if written < 0 && errno == EINTR { continue }
                        guard written > 0 else {
                            failed = true
                            break
                        }
                        offset += written
                    }
                }
            }
        }
    }
#endif
