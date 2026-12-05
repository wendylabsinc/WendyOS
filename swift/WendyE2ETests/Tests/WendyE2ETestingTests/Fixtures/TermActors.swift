import Dispatch
import Foundation

#if os(macOS)
    import Darwin
#else
    import Glibc
#endif

// Two independent actors in the inherited owned group. The leader never
// forwards TERM: it waits for the child's own handler and normal zero exit.
let directory = URL(fileURLWithPath: CommandLine.arguments[1])
let isChild = CommandLine.arguments.last == "child"

func spawnChild() -> pid_t {
    var child: pid_t = -1
    var argv = [strdup(CommandLine.arguments[0]), strdup(directory.path), strdup("child"), nil]
    var environment: [UnsafeMutablePointer<CChar>?] = [nil]
    defer { for argument in argv { free(argument) } }
    guard posix_spawn(&child, CommandLine.arguments[0], nil, nil, &argv, &environment) == 0 else {
        exit(80)
    }
    return child
}

let descendant = isChild ? -1 : spawnChild()
signal(SIGTERM, SIG_IGN)
let term = DispatchSource.makeSignalSource(
    signal: SIGTERM,
    queue: DispatchQueue(label: "term-actor")
)
term.setEventHandler {
    if !isChild {
        var status: Int32 = 0
        var waited: pid_t
        repeat { waited = waitpid(descendant, &status, 0) } while waited < 0 && errno == EINTR
        guard waited == descendant, status == 0 else { exit(81) }
    }
    do {
        try Data().write(
            to: directory.appendingPathComponent(
                isChild ? "child-terminated-by-supervisor" : "leader-terminated-by-supervisor"
            )
        )
        exit(0)
    } catch { exit(82) }
}
term.setRegistrationHandler {
    do {
        let bytes = isChild ? Data(String(getpid()).utf8) : Data()
        try bytes.write(
            to: directory.appendingPathComponent(isChild ? "child-up" : "leader-up"),
            options: .atomic
        )
    } catch { exit(83) }
}
term.resume()
withExtendedLifetime(term) { dispatchMain() }
