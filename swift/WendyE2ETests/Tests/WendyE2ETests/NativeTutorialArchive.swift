import Foundation
import Testing
import WendyE2ETesting

/// Inspect the real gzip/tar stream without extracting any archive member by pathname.
enum NativeTutorialArchive {
    static func verify(
        _ bytes: Data,
        compressed: Bool,
        diffID: String,
        source: Data,
        mode: Int,
        cli: WendyE2ESession,
        scratch: URL
    ) async throws {
        let file = scratch.appendingPathComponent(UUID().uuidString)
        let tar = file.appendingPathExtension("tar")
        let payload = file.appendingPathExtension("payload")
        let q = LocalCLIAssertions.quote
        if compressed {
            try NativeTutorialImage.require(
                bytes.starts(with: [0x1f, 0x8b]),
                "Expected a gzip-compressed tutorial layer"
            )
            try bytes.write(to: file, options: .withoutOverwriting)
            try await cli.sh("ulimit -f 32768 && gzip -dc " + q(file.path) + " > " + q(tar.path)) {
                try $0.requireSuccess()
            }
        } else {
            try bytes.write(to: tar, options: .withoutOverwriting)
        }
        let hashed = try AppsFixtureFiles.withDirectory(cli, path: scratch.path) {
            try $0.sha256(tar.lastPathComponent, limit: 16 << 20)
        }
        try NativeTutorialImage.require(
            "sha256:" + hashed.hex == diffID,
            "Uncompressed application layer diff ID differs"
        )
        let listing = try await cli.sh("LC_ALL=C tar --numeric-owner -tvf " + q(tar.path)) {
            result in
            try result.requireSuccess()
            return result.stdout.split(whereSeparator: \.isNewline).map(String.init)
        }
        let members = listing.filter { !$0.hasPrefix("d") }
        guard members.count == 1, let row = members.first else {
            throw AppTerminalError("Expected one regular application payload in its layer")
        }
        let fields = row.split(whereSeparator: \.isWhitespace)
        let ownerIsRoot =
            cli.machine.os == .linux
            ? fields.count == 6 && fields[1] == "0/0"
            : fields.count == 9 && fields[2] == "0" && fields[3] == "0"
        guard ownerIsRoot, fields.first.map(String.init) == permissions(mode),
            fields.last == "app/app.py"
        else {
            throw AppTerminalError("Unexpected application tar member path, type, owner or mode")
        }
        try await cli.sh("tar -xOf " + q(tar.path) + " app/app.py > " + q(payload.path)) {
            try $0.requireSuccess()
        }
        let actual = try AppsFixtureFiles.withDirectory(cli, path: scratch.path) {
            try $0.read(payload.lastPathComponent)
        }
        try NativeTutorialImage.require(actual == source, "Packaged tutorial source bytes differ")
    }

    private static func permissions(_ mode: Int) -> String {
        var result = "-"
        for (shift, flag, special) in [(6, 0o4000, "s"), (3, 0o2000, "s"), (0, 0o1000, "t")] {
            let group = (mode >> shift) & 7
            result += group & 4 == 0 ? "-" : "r"
            result += group & 2 == 0 ? "-" : "w"
            if mode & flag != 0 {
                result += group & 1 == 0 ? special.uppercased() : special
            } else {
                result += group & 1 == 0 ? "-" : "x"
            }
        }
        return result
    }
}
