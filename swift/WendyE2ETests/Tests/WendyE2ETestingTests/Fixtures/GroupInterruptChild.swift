import Dispatch
import Foundation

#if os(macOS)
    import Darwin
#else
    import Glibc
#endif

let child = CommandLine.arguments.last == "child"
signal(SIGINT, SIG_IGN)
let interrupt = DispatchSource.makeSignalSource(
    signal: SIGINT,
    queue: DispatchQueue(label: "interrupt")
)
interrupt.setEventHandler {
    FileHandle.standardOutput.write(Data((child ? "child-INT\n" : "leader-INT\n").utf8))
}
interrupt.resume()

var descendant: pid_t = -1
var inputPipe: [Int32] = [-1, -1]
if !child {
    guard pipe(&inputPipe) == 0 else { exit(80) }
    var actions: posix_spawn_file_actions_t? = nil
    #if os(Linux)
        var linuxActions = posix_spawn_file_actions_t()
        guard posix_spawn_file_actions_init(&linuxActions) == 0 else { exit(81) }
        posix_spawn_file_actions_adddup2(&linuxActions, inputPipe[0], STDIN_FILENO)
        posix_spawn_file_actions_addclose(&linuxActions, inputPipe[1])
    #else
        guard posix_spawn_file_actions_init(&actions) == 0 else { exit(81) }
        posix_spawn_file_actions_adddup2(&actions, inputPipe[0], STDIN_FILENO)
        posix_spawn_file_actions_addclose(&actions, inputPipe[1])
    #endif
    var argv = [strdup(CommandLine.arguments[0]), strdup("child"), nil]
    var environment: [UnsafeMutablePointer<CChar>?] = [nil]
    #if os(macOS)
        let error = posix_spawn(
            &descendant,
            CommandLine.arguments[0],
            &actions,
            nil,
            &argv,
            &environment
        )
        posix_spawn_file_actions_destroy(&actions)
    #else
        let error = posix_spawn(
            &descendant,
            CommandLine.arguments[0],
            &linuxActions,
            nil,
            &argv,
            &environment
        )
        posix_spawn_file_actions_destroy(&linuxActions)
    #endif
    for argument in argv { free(argument) }
    guard error == 0 else { exit(82) }
    close(inputPipe[0])
}
FileHandle.standardOutput.write(
    Data("\(child ? "child" : "leader")-ready \(getpid()) \(getpgrp())\n".utf8)
)
var byte: UInt8 = 0
while true {
    let count = read(STDIN_FILENO, &byte, 1)
    if count == 1 && byte != 10 { continue }
    if count < 0 && errno == EINTR { continue }
    guard count == 1 else { exit(83) }
    break
}
if !child {
    guard write(inputPipe[1], "release\n", 8) == 8 else { exit(84) }
    close(inputPipe[1])
    var status: Int32 = 0
    var waited: pid_t
    repeat { waited = waitpid(descendant, &status, 0) } while waited < 0 && errno == EINTR
    guard waited == descendant, status == 0 else { exit(85) }
    FileHandle.standardOutput.write(Data("child-exit 0\n".utf8))
}
exit(0)
