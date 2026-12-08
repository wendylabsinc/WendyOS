import Foundation

#if os(macOS)
    import Darwin
#elseif os(Linux)
    import Glibc
#endif

#if os(macOS) || os(Linux)
    package enum FirstAppPythonPackage {
        /// Run each command on the CLI machine. Execute the installed entry point
        /// outside the source directory so the checkout cannot satisfy its import.
        package static func install<Result>(
            wheelhouse: String,
            work: String,
            temporary: String,
            run: ([String], String) async throws -> Result
        ) async throws -> Result {
            let wheels = URL(
                fileURLWithPath: wheelhouse,
                relativeTo: URL(fileURLWithPath: work, isDirectory: true)
            ).standardizedFileURL.resolvingSymlinksInPath()
            var directory: ObjCBool = false
            guard FileManager.default.fileExists(atPath: wheels.path, isDirectory: &directory),
                directory.boolValue
            else { throw CocoaError(.fileReadNoSuchFile) }
            let target = URL(fileURLWithPath: temporary).appendingPathComponent(
                "installed-first-app"
            )
            guard mkdir(target.path, 0o700) == 0 else {
                throw POSIXError(.init(rawValue: errno) ?? .EIO)
            }
            let scripts = target.appendingPathComponent("bin")
            _ = try await run(["python3", "-m", "venv", target.path], work)
            _ = try await run(
                [
                    scripts.appendingPathComponent("python").path, "-m", "pip", "install",
                    "--no-index", "--no-cache-dir", "--find-links", wheels.path, ".",
                ],
                work
            )
            let outside = target.appendingPathComponent("outside-source")
            try FileManager.default.createDirectory(at: outside, withIntermediateDirectories: false)
            return try await run([scripts.appendingPathComponent("first_app").path], outside.path)
        }
    }
#endif
