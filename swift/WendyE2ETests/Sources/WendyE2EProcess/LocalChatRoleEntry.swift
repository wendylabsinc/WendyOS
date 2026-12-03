import Foundation

#if os(Linux)
    import CLocalChatPlatform
    import Glibc
#endif

/// A pre-exec security boundary, not a journey driver. The scenario owns every process/protocol.
enum LocalChatRoleEntry {
    struct Failure: Error, CustomStringConvertible { let description: String }

    struct Request: Decodable {
        let role: String
        let root: String
        let unit: String
        let prompt: String?
        let workspaceRead: Bool
        let interactive: Bool
        let serviceArguments: [String]?
        let token: String?
    }

    static func require(_ value: @autoclosure () throws -> Bool, _ message: String) throws {
        guard try value() else { throw Failure(description: message) }
    }

    /// PID1 holds only the owned namespace and reaps orphans; it never drives a test.
    static func hold(nonce: String) throws {
        #if os(Linux)
            try require(
                getuid() == 0 && getpid() == 1
                    && UUID(uuidString: nonce)?.uuidString.lowercased() == nonce
                    && ProcessInfo.processInfo.environment["LOCAL_CHAT_OWNER"] == nonce,
                "Invalid chat namespace holder"
            )
            try require(
                local_chat_holder_prepare() == 0,
                "Could not install holder termination handlers"
            )
            while local_chat_holder_stopping() == 0 {
                var status: Int32 = 0
                while true {
                    let pid = waitpid(-1, &status, WNOHANG)
                    if pid > 0 { continue }
                    if pid < 0 && errno == EINTR { continue }
                    try require(
                        pid == 0 || errno == ECHILD,
                        "Namespace holder could not reap an orphan"
                    )
                    break
                }
                usleep(20_000)
            }
        #else
            throw Failure(description: "Chat namespace holder requires Linux")
        #endif
    }

    static func run(requestPath: String) throws -> Never {
        #if os(Linux)
            let requestURL = URL(fileURLWithPath: requestPath)
            try require(
                requestURL.path == requestURL.resolvingSymlinksInPath().path,
                "Redirected role request"
            )
            let metadata = try FileManager.default.attributesOfItem(atPath: requestPath)
            try require(
                metadata[.type] as? FileAttributeType == .typeRegular
                    && (metadata[.ownerAccountID] as? NSNumber)?.intValue == 0
                    && (metadata[.referenceCount] as? NSNumber)?.intValue == 1
                    && (metadata[.posixPermissions] as? NSNumber)?.intValue == 0o600,
                "Role request must be private, owned and unlinked"
            )
            let request = try JSONDecoder().decode(Request.self, from: Data(contentsOf: requestURL))
            try require(
                ["server", "client", "capture"].contains(request.role),
                "Unknown chat role"
            )
            let root = URL(fileURLWithPath: request.root)
            try require(
                root.path == root.resolvingSymlinksInPath().path
                    && root.lastPathComponent == request.role
                    && root.deletingLastPathComponent().lastPathComponent == "roles",
                "Unexpected role root"
            )
            try require(getuid() == 0 && getpid() == 1, "Role entry requires fresh root PID1")
            let state = root.deletingLastPathComponent().deletingLastPathComponent()
            let nonce = String(state.lastPathComponent.dropFirst("local-chat-".count))
            try require(
                state.lastPathComponent.hasPrefix("local-chat-")
                    && UUID(uuidString: nonce)?.uuidString.lowercased() == nonce
                    && request.unit == "wendy-local-chat-" + nonce + ".service",
                "Wrong role unit binding"
            )
            let group = "/sys/fs/cgroup/system.slice/" + request.unit
            try require(
                try read(group + "/cpu.max").trimmingCharacters(in: .whitespacesAndNewlines)
                    == "400000 100000"
                    && read(group + "/memory.max").trimmingCharacters(in: .whitespacesAndNewlines)
                        == "8589934592"
                    && read(group + "/memory.swap.max").trimmingCharacters(
                        in: .whitespacesAndNewlines
                    ) == "0"
                    && read(group + "/pids.max").trimmingCharacters(in: .whitespacesAndNewlines)
                        == "256",
                "Role cgroup resource bounds differ"
            )
            let membership = open(group + "/cgroup.procs", O_WRONLY | O_CLOEXEC | O_NOFOLLOW)
            try require(membership >= 0, "Could not join owned role cgroup")
            do { try writeAll(membership, Array("0\n".utf8)) } catch {
                close(membership)
                throw error
            }
            try require(close(membership) == 0, "Could not close role membership descriptor")
            try require(
                try read("/proc/self/cgroup").trimmingCharacters(in: .whitespacesAndNewlines)
                    == "0::/system.slice/" + request.unit,
                "Role failed to enter its owned resource boundary"
            )
            try require(
                local_chat_limit(Int32(LOCAL_CHAT_RLIMIT_FSIZE), 64 << 20, 64 << 20) == 0,
                "Could not bound role output files"
            )
            if request.role == "capture" {
                try require(
                    request.prompt == nil && !request.interactive && !request.workspaceRead
                        && request.serviceArguments == nil && request.token == nil,
                    "Unexpected capture parameters"
                )
                guard
                    let tcpdump = ["/usr/bin/tcpdump", "/usr/sbin/tcpdump"].first(where: {
                        (candidate: String) in
                        candidate.withCString { access($0, X_OK) == 0 }
                    })
                else {
                    throw Failure(description: "The qualified tcpdump executable is missing")
                }
                let arguments = [
                    tcpdump, "--immediate-mode", "-i", "lo", "-s", "0", "-U", "-nn", "-Z", "root",
                    "-w", state.appendingPathComponent("loopback.pcap").path, "tcp port 11434",
                ]
                try FileManager.default.removeItem(at: requestURL)
                try require(
                    dup2(STDOUT_FILENO, STDERR_FILENO) == STDERR_FILENO,
                    "Could not join capture log streams"
                )
                try exec(
                    arguments,
                    environment: ["PATH": "/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL": "C"]
                )
            }
            let uid: uid_t = request.role == "server" ? 45191 : 45192
            let maximumCapability = Int(
                try String(contentsOfFile: "/proc/sys/kernel/cap_last_cap", encoding: .utf8)
                    .trimmingCharacters(in: .whitespacesAndNewlines)
            )
            guard let maximumCapability, (0..<128).contains(maximumCapability) else {
                throw Failure(description: "Invalid kernel capability bound")
            }
            var env = [
                "HOME": request.role == "server" ? "/home/model" : "/home/chat",
                "PATH": "/bin", "LANG": "C.UTF-8", "TMPDIR": "/tmp",
            ]
            let binary: String
            var arguments: [String]
            if request.role == "server" {
                try require(
                    request.prompt == nil && !request.interactive && !request.workspaceRead
                        && request.serviceArguments == nil && request.token == nil,
                    "Unexpected server parameters"
                )
                binary = "/bin/ollama"
                arguments = ["serve"]
                env.merge([
                    "OLLAMA_NOPRUNE": "1", "OLLAMA_HOST": "127.0.0.1:11434",
                    "OLLAMA_MODELS": "/models",
                    "OLLAMA_NO_CLOUD": "1", "OLLAMA_NUM_PARALLEL": "1",
                    "OLLAMA_MAX_LOADED_MODELS": "1",
                    "OLLAMA_CONTEXT_LENGTH": "32768", "OLLAMA_KEEP_ALIVE": "5m",
                    "LD_LIBRARY_PATH": "/lib/ollama",
                ]) { _, new in new }
            } else {
                binary = "/bin/wendy"
                env.merge(["WENDY_ANALYTICS": "false", "GOCOVERDIR": "/tmp/coverage"]) { _, new in
                    new
                }
                if let service = request.serviceArguments {
                    try require(
                        service.first.map { ["serve", "send", "tasks", "get"].contains($0) } == true
                            && request.prompt == nil && !request.interactive
                            && !request.workspaceRead,
                        "Invalid Agent command"
                    )
                    guard let token = request.token else {
                        throw Failure(description: "Missing private task token")
                    }
                    try require(
                        token.count == 64 && token.allSatisfy { $0.isHexDigit && !$0.isUppercase },
                        "Invalid private task token"
                    )
                    env["WENDY_AGENT_TOKEN"] = token
                    arguments = ["agent"] + service
                } else {
                    try require(
                        request.token == nil
                            && (request.interactive
                                ? request.prompt == nil : request.prompt != nil),
                        "Invalid chat parameters"
                    )
                    arguments = [
                        "chat", "--provider", "ollama", "--model", "qwen2.5:0.5b", "--base-url",
                        "http://127.0.0.1:11434/v1", "--profile",
                        request.workspaceRead ? "developer" : "fleet",
                        "--no-memory", "--max-tokens", "256",
                    ]
                    if let prompt = request.prompt { arguments += ["--json", "--prompt", prompt] }
                    if request.interactive {
                        env["TERM"] = "xterm-256color"
                        env["COLORFGBG"] = "15;0"
                    }
                }
            }
            // Allocate argv/env before chroot; no executable, source or credential path is added inside it.
            let argv = ([binary] + arguments).map { strdup($0) } + [nil]
            let environment =
                env.sorted(by: { $0.key < $1.key }).map { strdup($0.key + "=" + $0.value) } + [nil]
            defer { for pointer in argv + environment { free(pointer) } }
            try FileManager.default.removeItem(at: requestURL)
            let procTarget = root.appendingPathComponent(
                request.role == "server" ? "tasks" : "proc"
            ).path
            try mountFilesystem(
                source: "proc",
                target: procTarget,
                type: "proc",
                flags: UInt(MS_NOSUID | MS_NODEV | MS_NOEXEC),
                data: "hidepid=2,subset=pid"
            )
            if request.role == "server" {
                for name in ["cpuinfo", "meminfo"] {
                    let target = root.appendingPathComponent("proc/" + name).path
                    try mountFilesystem(
                        source: "/proc/" + name,
                        target: target,
                        type: nil,
                        flags: UInt(MS_BIND),
                        data: nil
                    )
                    try mountFilesystem(
                        source: nil,
                        target: target,
                        type: nil,
                        flags: UInt(
                            MS_REMOUNT | MS_BIND | MS_RDONLY | MS_NOSUID | MS_NODEV | MS_NOEXEC
                        ),
                        data: nil
                    )
                }
            }
            try require(chroot(root.path) == 0, "Could not enter role root: \(errno)")
            try require(
                chdir(request.role == "client" ? "/project" : "/home/model") == 0,
                "Could not enter role working directory"
            )
            try require(
                local_chat_prctl(Int32(PR_SET_NO_NEW_PRIVS), 1) == 0,
                "Could not set no-new-privileges"
            )
            for capability in 0...maximumCapability {
                try require(
                    local_chat_prctl(Int32(PR_CAPBSET_DROP), UInt(capability)) == 0,
                    "Could not drop bounding capability"
                )
            }
            try require(
                setgroups(0, nil) == 0 && setgid(uid) == 0 && setuid(uid) == 0,
                "Could not drop role identity"
            )
            try require(
                local_chat_limit(Int32(LOCAL_CHAT_RLIMIT_CORE), 0, 0) == 0
                    && local_chat_limit(Int32(LOCAL_CHAT_RLIMIT_NOFILE), 512, 512) == 0,
                "Could not bound role resources"
            )
            let status = try read("/proc/self/status")
            let fields = Dictionary(
                uniqueKeysWithValues: status.split(separator: "\n").compactMap {
                    line -> (String, String)? in
                    guard let colon = line.firstIndex(of: ":") else { return nil }
                    return (
                        String(line[..<colon]),
                        String(line[line.index(after: colon)...]).trimmingCharacters(
                            in: .whitespaces
                        )
                    )
                }
            )
            for key in ["CapEff", "CapPrm", "CapBnd", "CapAmb"] {
                try require(
                    fields[key].flatMap { UInt64($0, radix: 16) } == 0,
                    "Role retains capabilities"
                )
            }
            try require(
                fields["NoNewPrivs"] == "1" && getgroups(0, nil) == 0,
                "Role privilege barrier is incomplete"
            )
            try require(
                fields["Uid"]?.split(whereSeparator: { $0.isWhitespace }).map(String.init)
                    == Array(repeating: String(uid), count: 4),
                "Role UID set is incomplete"
            )
            try require(
                try list("/proc").filter { $0.allSatisfy(\.isNumber) } == ["1"],
                "Role process table is not private"
            )
            let allowedRoot: Set<String> = [
                "bin", "dev", "etc", "home", "lib", "usr", "proc", "tasks", "tmp", "project",
                "models", "lib64",
            ]
            try require(
                try Set(list("/")).isSubset(of: allowedRoot),
                "Unexpected role root entries"
            )
            var expectedEtc: Set<String> = ["hosts", "passwd"]
            if request.serviceArguments != nil {
                let config = try info("/etc/agent.json")
                try require(
                    config.st_mode & S_IFMT == S_IFREG && access("/etc/agent.json", W_OK) != 0,
                    "Agent config is not immutable"
                )
                expectedEtc.insert("agent.json")
            }
            try require(
                try Set(list("/etc")) == expectedEtc
                    && Set(list("/dev")) == ["null", "random", "urandom", "zero"],
                "Unexpected role configuration/device files"
            )
            try require(
                try Set(list("/home")) == [request.role == "client" ? "chat" : "model"],
                "Unexpected role home"
            )
            for path in [
                "/sys", "/run", "/var", "/source", "/root", "/home/ai.guest", "/proc/kcore",
                "/proc/sys", "/dev/sda", "/dev/kvm", "/proc/2",
            ] {
                try require(!exists(path), "Host path visible inside role: \(path)")
            }
            try require(
                access("/project", W_OK) != 0 && access("/bin", W_OK) != 0,
                "Role may write immutable paths"
            )
            let project = try info("/project")
            try require(project.st_mode & S_IFMT == S_IFDIR, "Redirected project root")
            if request.workspaceRead {
                let fixture = try info("/project/fixture.txt")
                try require(
                    try list("/project") == ["fixture.txt"] && fixture.st_mode & S_IFMT == S_IFREG
                        && fixture.st_uid == 0 && fixture.st_mode & 0o777 == 0o444,
                    "Invalid workspace fixture"
                )
            } else {
                try require(try list("/project").isEmpty, "Unexpected project contents")
            }
            if request.role == "client" {
                try require(
                    !exists("/models") && !exists("/bin/ollama"),
                    "Client can access model files"
                )
            } else {
                let metadata = try info("/models/manifests-v2")
                try require(
                    metadata.st_uid == uid && metadata.st_mode & 0o777 == 0o700
                        && metadata.st_dev != info("/models").st_dev
                        && access("/models/manifests-v2", W_OK) == 0,
                    "Model metadata is not a private writable mount"
                )
                try require(
                    try list("/models/manifests-v2").isEmpty,
                    "Model metadata mount was reused"
                )
                for path in try descendants("/models") where !path.hasPrefix("/models/manifests-v2")
                {
                    let metadata = try info(path)
                    try require(
                        metadata.st_uid == 0 && metadata.st_mode & S_IFMT != S_IFLNK
                            && access(path, W_OK) != 0,
                        "Model payload is writable/redirected"
                    )
                }
            }
            if request.interactive {
                try require(
                    (0...2).allSatisfy { isatty($0) == 1 },
                    "Interactive role needs a real terminal"
                )
                try require(
                    mkdir("/home/chat/.wendy", 0o700) == 0,
                    "Could not create fresh completion config"
                )
                let fd = open(
                    "/home/chat/.wendy/config.json",
                    O_WRONLY | O_CREAT | O_EXCL | O_NOFOLLOW,
                    0o600
                )
                try require(fd >= 0, "Could not create private completion config")
                do { try writeAll(fd, Array("{\"completionPromptDismissed\":true}".utf8)) } catch {
                    close(fd)
                    throw error
                }
                try require(close(fd) == 0, "Could not close completion config")
            }
            if request.role == "server" || request.serviceArguments?.first == "serve" {
                try require(
                    dup2(STDOUT_FILENO, STDERR_FILENO) == STDERR_FILENO,
                    "Could not join server log streams"
                )
            }
            try writeAll(
                2,
                Array(
                    "role-preflight {\"role\":\"\(request.role)\",\"uid\":\(uid),\"caps\":\"0\",\"pid\":1}\n"
                        .utf8
                )
            )
            let result = argv.withUnsafeBufferPointer { arguments in
                environment.withUnsafeBufferPointer { values in
                    execve(binary, arguments.baseAddress!, values.baseAddress!)
                }
            }
            throw Failure(description: "Role exec failed (\(result), errno \(errno))")
        #else
            throw Failure(description: "Local chat role entry requires Linux")
        #endif
    }

    #if os(Linux)
        static func exec(_ arguments: [String], environment: [String: String]) throws -> Never {
            let argv = arguments.map { strdup($0) } + [nil]
            let env =
                environment.sorted(by: { $0.key < $1.key }).map { strdup($0.key + "=" + $0.value) }
                + [nil]
            defer { for pointer in argv + env { free(pointer) } }
            let result = argv.withUnsafeBufferPointer { args in
                env.withUnsafeBufferPointer { values in
                    execve(arguments[0], args.baseAddress!, values.baseAddress!)
                }
            }
            throw Failure(description: "Role exec failed (\(result), errno \(errno))")
        }

        static func mountFilesystem(
            source: String?,
            target: String,
            type: String?,
            flags: UInt,
            data: String?
        ) throws {
            let source = source.flatMap { strdup($0) }
            let type = type.flatMap { strdup($0) }
            let data = data.flatMap { strdup($0) }
            defer {
                free(source)
                free(type)
                free(data)
            }
            try require(
                mount(source, target, type, flags, data) == 0,
                "Role mount failed: \(target), errno \(errno)"
            )
        }

        static func read(_ path: String) throws -> String {
            let fd = open(path, O_RDONLY | O_CLOEXEC)
            try require(fd >= 0, "Could not read role preflight: \(path)")
            defer { close(fd) }
            var result: [UInt8] = []
            var buffer = [UInt8](repeating: 0, count: 8192)
            while true {
                let count = Glibc.read(fd, &buffer, buffer.count)
                if count == 0 { break }
                if count < 0 && errno == EINTR { continue }
                try require(
                    count >= 0 && result.count + count <= 1 << 20,
                    "Invalid role preflight read"
                )
                result += buffer.prefix(count)
            }
            return String(decoding: result, as: UTF8.self)
        }

        static func info(_ path: String) throws -> stat {
            var result = stat()
            try require(lstat(path, &result) == 0, "Role lstat failed: \(path)")
            return result
        }

        static func exists(_ path: String) -> Bool {
            var result = stat()
            return lstat(path, &result) == 0 || ![ENOENT, ENOTDIR].contains(errno)
        }

        static func list(_ path: String) throws -> [String] {
            guard let directory = opendir(path) else {
                throw Failure(description: "Could not list role path: \(path)")
            }
            defer { closedir(directory) }
            var entries: [String] = []
            errno = 0
            while let entry = readdir(directory) {
                let name = withUnsafePointer(to: entry.pointee.d_name) { pointer in
                    pointer.withMemoryRebound(to: CChar.self, capacity: 256) { String(cString: $0) }
                }
                if name != "." && name != ".." { entries.append(name) }
                errno = 0
            }
            try require(errno == 0, "Could not finish role listing")
            return entries.sorted()
        }

        static func descendants(_ path: String) throws -> [String] {
            var result = [path]
            for name in try list(path) {
                let child = path + "/" + name
                if try info(child).st_mode & S_IFMT == S_IFDIR {
                    result += try descendants(child)
                } else {
                    result.append(child)
                }
            }
            return result
        }

        static func writeAll(_ fd: Int32, _ bytes: [UInt8]) throws {
            try bytes.withUnsafeBytes { buffer in
                var position = 0
                while position < buffer.count {
                    let count = Glibc.write(
                        fd,
                        buffer.baseAddress!.advanced(by: position),
                        buffer.count - position
                    )
                    if count < 0 && errno == EINTR { continue }
                    try require(count > 0, "Could not write role preflight/config")
                    position += count
                }
            }
        }
    #endif
}
