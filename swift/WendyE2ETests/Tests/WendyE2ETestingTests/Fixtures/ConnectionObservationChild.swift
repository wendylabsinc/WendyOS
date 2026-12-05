import Foundation

#if os(macOS)
    import Darwin
#else
    import Glibc
#endif

func contact(_ endpoint: String, reply: Bool = false) throws {
    let parts = endpoint.split(separator: ":")
    guard parts.count == 2, let port = UInt16(parts[1]) else {
        throw CocoaError(.fileReadCorruptFile)
    }
    #if os(macOS)
        let fd = socket(AF_INET, SOCK_STREAM, 0)
    #else
        let fd = socket(AF_INET, Int32(SOCK_STREAM.rawValue), 0)
    #endif
    guard fd >= 0 else { throw CocoaError(.fileReadUnknown) }
    defer { close(fd) }
    var address = sockaddr_in()
    address.sin_family = sa_family_t(AF_INET)
    address.sin_addr.s_addr = inet_addr("127.0.0.1")
    address.sin_port = port.bigEndian
    #if os(macOS)
        address.sin_len = UInt8(MemoryLayout<sockaddr_in>.size)
    #endif
    let status = withUnsafePointer(to: &address) {
        $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
            connect(fd, $0, socklen_t(MemoryLayout<sockaddr_in>.size))
        }
    }
    guard status == 0 else { throw CocoaError(.fileReadUnknown) }
    if reply {
        var byte: UInt8 = 0
        guard read(fd, &byte, 1) == 1, byte == 80 else { throw CocoaError(.fileReadUnknown) }
    }
}

let mode = CommandLine.arguments[1]
let primary = CommandLine.arguments[2]
if mode == "peer" {
    #if os(macOS)
        let fd = socket(AF_INET, SOCK_STREAM, 0)
    #else
        let fd = socket(AF_INET, Int32(SOCK_STREAM.rawValue), 0)
    #endif
    guard fd >= 0 else { exit(80) }
    defer { close(fd) }
    var address = sockaddr_in()
    address.sin_family = sa_family_t(AF_INET)
    address.sin_addr.s_addr = inet_addr("127.0.0.1")
    #if os(macOS)
        address.sin_len = UInt8(MemoryLayout<sockaddr_in>.size)
    #endif
    var length = socklen_t(MemoryLayout<sockaddr_in>.size)
    let bound = withUnsafeMutablePointer(to: &address) {
        $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
            bind(fd, $0, length) == 0 && listen(fd, 16) == 0 && getsockname(fd, $0, &length) == 0
        }
    }
    guard bound else { exit(81) }
    FileHandle.standardOutput.write(
        try JSONSerialization.data(withJSONObject: [
            "pid": getpid(), "endpoint": "127.0.0.1:\(UInt16(bigEndian: address.sin_port))",
        ]) + Data([10])
    )
    let deadline = ContinuousClock.now.advanced(by: .seconds(90))
    while .now < deadline {
        var items = [
            pollfd(fd: fd, events: Int16(POLLIN), revents: 0),
            pollfd(fd: STDIN_FILENO, events: Int16(POLLIN), revents: 0),
        ]
        let available = poll(&items, 2, 100)
        if available < 0 && errno == EINTR { continue }
        guard available >= 0 else { exit(82) }
        if items[1].revents != 0 { exit(0) }
        if items[0].revents != 0 {
            let client = accept(fd, nil, nil)
            guard client >= 0 else { exit(83) }
            var byte: UInt8 = 80
            guard write(client, &byte, 1) == 1 else { exit(84) }
            close(client)
        }
    }
    exit(85)
}
if mode == "probe-peer" {
    try contact(primary, reply: true)
    print("peer-alive")
    exit(0)
}
let environment = ProcessInfo.processInfo.environment
let root = URL(fileURLWithPath: FileManager.default.currentDirectoryPath)
try Data(String(getpid()).utf8).write(to: root.appendingPathComponent("child-pid"))
if mode == "disclose" {
    FileHandle.standardOutput.write(Data("alpha-API-SENTINEL".utf8))
    exit(0)
}
if mode.hasPrefix("utf8-") {
    let diagnostics = mode.hasSuffix("-stderr")
    let stream = diagnostics ? FileHandle.standardError : FileHandle.standardOutput
    var bytes = Data(
        (diagnostics ? "provide a context name when not running interactively\n" : "").utf8
    )
    bytes.append(contentsOf: mode.contains("invalid") ? [0xff] : [0xef, 0xbf, 0xbd])
    stream.write(bytes)
    exit(diagnostics ? 1 : 0)
}
if mode == "timeout" || mode == "partial-timeout" {
    if mode == "partial-timeout" {
        FileHandle.standardOutput.write(Data("partial stdout\n".utf8))
        FileHandle.standardError.write(Data("partial stderr\n".utf8))
    }
    sleep(60)
    exit(99)
}
if mode == "signal" {
    raise(SIGTERM)
    exit(99)
}
var input: UInt8 = 0
let eof = read(STDIN_FILENO, &input, 1) == 0
var details: [String: Any] = ["environment": environment, "stdinEOF": eof, "cwd": root.path]
if mode != "none" && mode != "secondary" && !mode.hasPrefix("exit-") { try contact(primary) }
if mode == "both" || mode == "default" || mode == "secondary" {
    let configURL = URL(fileURLWithPath: environment["WENDY_CONFIG_DIR"]!).appendingPathComponent(
        "config.json"
    )
    let bytes = try Data(contentsOf: configURL)
    let config = try JSONSerialization.jsonObject(with: bytes) as! [String: Any]
    if mode == "both" || mode == "secondary" { try contact(config["defaultDevice"] as! String) }
    details["snapshotEqual"] =
        bytes == (try Data(contentsOf: root.appendingPathComponent("before-config/config.json")))
}
try JSONSerialization.data(withJSONObject: details).write(
    to: root.appendingPathComponent("child-details.json")
)
// Split a UTF-8 scalar across writes to exercise raw pipe collection.
let out = Array("sample stdout 🐧\n".utf8)
FileHandle.standardOutput.write(Data(out.dropLast(3)))
usleep(1000)
FileHandle.standardOutput.write(Data(out.suffix(3)))
let success = CommandLine.arguments.last == "--success"
if !success { FileHandle.standardError.write(Data("sample stderr\n".utf8)) }
exit(success ? 0 : mode == "exit-one" ? 1 : mode == "exit-23" ? 23 : 17)
