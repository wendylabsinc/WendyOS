import Foundation

#if os(macOS)
    import Darwin
#else
    import Glibc
#endif

func contact(_ endpoint: String) throws {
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
}

let mode = CommandLine.arguments[1]
let primary = CommandLine.arguments[2]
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
if mode == "timeout" {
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
if mode != "none" { try contact(primary) }
if mode == "both" || mode == "default" {
    let configURL = URL(fileURLWithPath: environment["WENDY_CONFIG_DIR"]!).appendingPathComponent(
        "config.json"
    )
    let bytes = try Data(contentsOf: configURL)
    let config = try JSONSerialization.jsonObject(with: bytes) as! [String: Any]
    if mode == "both" { try contact(config["defaultDevice"] as! String) }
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
exit(success ? 0 : 17)
