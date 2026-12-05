import ArgumentParser
import Foundation

#if os(macOS)
    import Darwin
#elseif os(Linux)
    import Glibc
    import CoreFoundation
    import CDispatch
#endif

/// Stream the original CLI-referenced log into this command's normal scenario recording.
struct BuildFailureLogCommand: ParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "_build-failure-log",
        shouldDisplay: false
    )
    @Argument var path: String

    func run() throws {
        #if os(macOS) || os(Linux)
            let prefix = "wendy-build-image-"
            let suffix = ".log"
            guard let tmp = ProcessInfo.processInfo.environment["TMPDIR"], tmp.hasPrefix("/"),
                let slash = path.lastIndex(of: "/"), path[..<slash].utf8.elementsEqual(tmp.utf8),
                let canonical = realpath(tmp, nil)
            else { throw ValidationError("Expected the CLI session temp directory") }
            defer { free(canonical) }
            guard String(cString: canonical).utf8.elementsEqual(tmp.utf8) else {
                throw ValidationError("Expected the original CLI session temp directory")
            }
            let name = path[path.index(after: slash)...]
            guard name.hasPrefix(prefix), name.hasSuffix(suffix) else {
                throw ValidationError("Expected an image build log")
            }
            let digits = name.dropFirst(prefix.count).dropLast(suffix.count)
            guard !digits.isEmpty, digits.utf8.allSatisfy({ (48...57).contains($0) }) else {
                throw ValidationError("Invalid image build log filename")
            }
            let dir = open(tmp, O_RDONLY | O_CLOEXEC | O_NOFOLLOW | O_DIRECTORY)
            guard dir >= 0 else {
                throw ValidationError("Cannot open the CLI session temp directory")
            }
            defer { _ = close(dir) }
            let fd = openat(dir, String(name), O_RDONLY | O_CLOEXEC | O_NOFOLLOW | O_NONBLOCK)
            guard fd >= 0 else { throw ValidationError("Cannot open the CLI-referenced build log") }
            let stream = FileHandle(fileDescriptor: fd, closeOnDealloc: true)
            defer { try? stream.close() }
            var st = stat()
            #if os(macOS)
                let mask = mode_t(Darwin.S_IFMT)
                let regular = mode_t(Darwin.S_IFREG)
            #else
                let mask = mode_t(Glibc.S_IFMT)
                let regular = mode_t(Glibc.S_IFREG)
            #endif
            guard fstat(fd, &st) == 0, st.st_mode & mask == regular, st.st_uid == geteuid(),
                st.st_nlink == 1
            else {
                throw ValidationError("Expected an owned, single-link regular image build log")
            }
            while let data = try stream.read(upToCount: 65536), !data.isEmpty {
                try FileHandle.standardOutput.write(contentsOf: data)
            }
        #else
            throw ValidationError("The private source-build fixture requires POSIX")
        #endif
    }
}
