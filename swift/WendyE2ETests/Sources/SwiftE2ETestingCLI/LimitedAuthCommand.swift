import ArgumentParser
import Foundation
import WendyE2ETesting

#if canImport(Darwin)
    import Darwin
#elseif canImport(Glibc)
    import Glibc
#endif

/// Runs as the original CLI user, before a scenario changes HOME.
struct LimitedAuthCommand: ParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "_limited-auth",
        shouldDisplay: false
    )
    @Argument var source: String
    @Argument var destination: String?

    func run() throws {
        #if os(macOS) || os(Linux) || os(Windows)
            do {
                let environment = ProcessInfo.processInfo.environment
                #if !os(Windows)
                    let home = environment["HOME"] ?? ""
                    guard home.hasPrefix("/") else { throw LimitedAuthFixture.invalid }
                #else
                    let home = environment["USERPROFILE"] ?? environment["HOME"] ?? ""
                    guard !home.isEmpty else { throw LimitedAuthFixture.invalid }
                #endif
                let fixture = try LimitedAuthFixture(
                    source: URL(fileURLWithPath: source),
                    personalConfig: URL(fileURLWithPath: home).appendingPathComponent(
                        ".wendy/config.json"
                    )
                )
                if let destination { try fixture.copy(to: URL(fileURLWithPath: destination)) }
            } catch {
                // Parser, I/O and credential errors can contain private paths or values.
                FileHandle.standardError.write(
                    Data((LimitedAuthFixture.invalid.message + "\n").utf8)
                )
                throw ExitCode.failure
            }
        #else
            throw ValidationError("Limited auth fixtures are unsupported on this host.")
        #endif
    }
}

struct LimitedAuthFixture {
    static let invalid = ValidationError(
        "Use a dedicated single-account fixture without refresh or registry credentials."
    )

    let document: [String: Any]
    let bytes: Data
    private let source: URL
    private let personalConfig: URL

    init(source: URL, personalConfig: URL, requireCLIEncoding: Bool = false) throws {
        self.source = source
        self.personalConfig = personalConfig
        #if os(macOS) || os(Linux)
            guard !CLIFixtureFile.sameFile(source, personalConfig) else { throw Self.invalid }
            bytes = try CLIFixtureFile.readRegular(source, excluding: personalConfig)
        #elseif os(Windows)
            bytes = try WindowsLimitedAuthFile.readRegular(source, excluding: personalConfig)
        #endif
        let inspection = requireCLIEncoding ? bytes : try Self.jsonUTF8(bytes)
        document = try Self.object(inspection, requireUniqueKeys: true)
        let accounts = document.filter { Self.folded($0.key) == "auth" }
        guard !Self.containsPersistentCredential(document), accounts.count <= 1,
            accounts.values.allSatisfy({ ($0 as? [Any]).map { $0.count <= 1 } == true })
        else { throw Self.invalid }
    }

    func copy(to destination: URL) throws {
        #if os(macOS) || os(Linux)
            guard !CLIFixtureFile.sameFile(destination, source),
                !CLIFixtureFile.sameFile(destination, personalConfig)
            else { throw Self.invalid }
            var leaf = stat()
            if lstat(destination.path, &leaf) == 0 {
                guard (leaf.st_mode & S_IFMT) == S_IFREG, leaf.st_uid == geteuid() else {
                    throw Self.invalid
                }
            } else if errno != ENOENT {
                throw Self.invalid
            }
            try CLIFixtureFile.publish(bytes, to: destination)
        #elseif os(Windows)
            try WindowsLimitedAuthFile.copy(
                bytes,
                to: destination,
                excluding: [source, personalConfig]
            )
        #endif
    }

    // json.loads(bytes) accepts UTF-8/16/32. Transcode only for inspection;
    // the saved file retains its original encoding, BOM and whitespace.
    private static func jsonUTF8(_ data: Data) throws -> Data {
        let prefix = Array(data.prefix(4))
        let encoding: String.Encoding
        if prefix.starts(with: [0, 0]) {
            encoding = .utf32BigEndian
        } else if prefix == [0xFF, 0xFE, 0, 0] || prefix.suffix(3) == [0, 0, 0] {
            encoding = .utf32LittleEndian
        } else if prefix.starts(with: [0xFE, 0xFF]) || prefix.first == 0 {
            encoding = .utf16BigEndian
        } else if prefix.starts(with: [0xFF, 0xFE]) || prefix.dropFirst().first == 0 {
            encoding = .utf16LittleEndian
        } else {
            return data.starts(with: [0xEF, 0xBB, 0xBF]) ? Data(data.dropFirst(3)) : data
        }
        guard let text = String(data: data, encoding: encoding),
            text.data(using: encoding) == data
        else { throw invalid }
        let utf8 = Data(text.utf8)
        return utf8.starts(with: [0xEF, 0xBB, 0xBF]) ? Data(utf8.dropFirst(3)) : utf8
    }

    private static func object(
        _ bytes: Data,
        requireUniqueKeys: Bool
    ) throws -> [String: Any] {
        do {
            return try WendyFixtureJSON.object(bytes, requireUniqueKeys: requireUniqueKeys)
        } catch WendyFixtureJSON.Failure.repeatedMembers {
            throw ValidationError("Repeated JSON members in the dedicated fixture.")
        } catch WendyFixtureJSON.Failure.invalidObject {
            throw ValidationError("Expected a JSON object in device cache preflight.")
        } catch {
            throw ValidationError("Expected a UTF-8 JSON object in device cache preflight.")
        }
    }

    private static func folded(_ key: String) -> String {
        key.folding(options: .caseInsensitive, locale: Locale(identifier: "en_US_POSIX"))
    }

    private static func containsPersistentCredential(_ value: Any) -> Bool {
        if let object = value as? [String: Any] {
            return object.contains { key, child in
                ["refreshtoken", "registryprivatekey", "registrykeyid"].contains(folded(key))
                    || containsPersistentCredential(child)
            }
        }
        return (value as? [Any])?.contains(where: containsPersistentCredential) ?? false
    }
}
