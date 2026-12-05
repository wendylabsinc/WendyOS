import Foundation
import Testing

#if os(macOS) || os(Linux)
    @Suite struct SimulatorStorageControls {
        @Test func `hashes exactly the pinned release prefix of the grown disk`() throws {
            let parent = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
            try FileManager.default.createDirectory(at: parent, withIntermediateDirectories: false)
            defer { try? FileManager.default.removeItem(at: parent) }
            let disk = parent.appendingPathComponent("disk.img")
            let expected = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
            for contents in ["abc", "abc-grown-disk"] {
                try Data(contents.utf8).write(to: disk)
                #expect(try SimulatorStorage.prefixHash(disk, bytes: 3) == expected)
            }
            try Data("ab".utf8).write(to: disk)
            #expect(throws: (any Error).self) { try SimulatorStorage.prefixHash(disk, bytes: 3) }
            let link = parent.appendingPathComponent("linked.img")
            try FileManager.default.createSymbolicLink(at: link, withDestinationURL: disk)
            #expect(throws: (any Error).self) { try SimulatorStorage.prefixHash(link, bytes: 1) }
        }

        @Test func `checks the owned release disk and rejects replacement or unsafe storage`()
            throws
        {
            let files = FileManager.default
            let parent = files.temporaryDirectory.appendingPathComponent(UUID().uuidString)
            try files.createDirectory(at: parent, withIntermediateDirectories: false)
            defer { try? files.removeItem(at: parent) }
            let name = "e2e-01234567-89a"
            let storage = try SimulatorStorage(name: name, parent: parent)
            try files.createDirectory(
                at: storage.root,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            try files.createDirectory(at: storage.machine, withIntermediateDirectories: true)
            let marker = storage.root.appendingPathComponent("scenario-owner")
            try Data(parent.path.utf8).write(to: marker)
            try storage.requireOwner(work: parent.path)
            #expect(throws: (any Error).self) {
                try storage.requireOwner(work: "/another-scenario")
            }
            #expect(throws: (any Error).self) {
                try SimulatorStorage(name: "../foreign", parent: parent)
            }

            func sparse(_ url: URL, bytes: UInt64) throws {
                try Data().write(to: url, options: .withoutOverwriting)
                try files.setAttributes([.posixPermissions: 0o600], ofItemAtPath: url.path)
                let file = try FileHandle(forWritingTo: url)
                defer { try? file.close() }
                try file.truncate(atOffset: bytes)
            }
            func metadata(_ mac: String) throws {
                let meta: [String: Any] = [
                    "name": name, "imageSource": "release", "imageVersion": "0.21.0",
                    "arch": "arm64",
                    "mac": mac, "createdAt": "2026-12-04T00:00:00Z", "diskBytes": Int64(16) << 30,
                ]
                try JSONSerialization.data(withJSONObject: meta, options: .sortedKeys)
                    .write(to: storage.machine.appendingPathComponent("meta.json"))
            }

            try Data(#"{"arch":"arm64"}"#.utf8).write(
                to: storage.machine.appendingPathComponent("guest-arch.json")
            )
            try sparse(storage.disk, bytes: 16 << 30)
            let efi = storage.machine.appendingPathComponent("efivars.fd")
            try sparse(efi, bytes: 64 << 20)
            try metadata("02:01:02:03:04:05")
            let original = try storage.identity()
            #expect(try storage.identity() == original)
            let initialMetadata = try Data(contentsOf: storage.metadataFile)
            var booted = try #require(
                JSONSerialization.jsonObject(with: initialMetadata) as? [String: Any]
            )
            booted["agentPort"] = 25151
            booted["hostname"] = "wendyos-vm"
            try JSONSerialization.data(withJSONObject: booted).write(to: storage.metadataFile)
            #expect(try Data(contentsOf: storage.metadataFile) != initialMetadata)
            #expect(try storage.identity() == original)
            booted["createdAt"] = "2026-12-05T00:00:00Z"
            try JSONSerialization.data(withJSONObject: booted).write(to: storage.metadataFile)
            #expect(try storage.identity() != original)
            for mac in ["01:01:02:03:04:05", "00:01:02:03:04:05", "02:00:bad"] {
                try metadata(mac)
                #expect(throws: (any Error).self) { try storage.identity() }
            }
            try metadata(original.mac)
            try files.setAttributes([.posixPermissions: 0o644], ofItemAtPath: storage.disk.path)
            #expect(throws: (any Error).self) { try storage.identity() }
            try files.setAttributes([.posixPermissions: 0o600], ofItemAtPath: storage.disk.path)
            let moved = storage.machine.appendingPathComponent("other.img")
            try files.moveItem(at: storage.disk, to: moved)
            try files.createSymbolicLink(at: storage.disk, withDestinationURL: moved)
            #expect(throws: (any Error).self) { try storage.identity() }
            try files.removeItem(at: storage.disk)
            try sparse(storage.disk, bytes: 16 << 30)
            #expect(try storage.identity() != original)
            try Data().write(to: efi)
            #expect(throws: (any Error).self) { try storage.identity() }
        }
    }
#endif
