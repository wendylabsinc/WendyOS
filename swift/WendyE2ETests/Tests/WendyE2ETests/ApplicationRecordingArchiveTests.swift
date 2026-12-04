#if os(macOS) || os(Linux)
    import Foundation
    import Testing

    struct ApplicationRecordingArchiveTests {
        private let files = FileManager.default

        private func withWorkspace(_ body: (URL, ApplicationRecordingArchive) throws -> Void) throws
        {
            let root = files.temporaryDirectory.resolvingSymlinksInPath().appendingPathComponent(
                UUID().uuidString
            )
            try files.createDirectory(at: root, withIntermediateDirectories: false)
            defer { try? files.removeItem(at: root) }
            try body(
                root,
                ApplicationRecordingArchive(directory: root.appendingPathComponent("exports/app"))
            )
        }

        @Test func archiveKeepsPartialEvidenceAndRequiresCompleteExport() throws {
            try withWorkspace { work, archive in
                let bytes = Data([0, 27, 128, 255])
                try bytes.write(to: work.appendingPathComponent("plain.wdr"))
                try archive.save(from: work, episode: false, complete: false)
                #expect(
                    try Data(contentsOf: archive.directory.appendingPathComponent("plain.wdr"))
                        == bytes
                )
                #expect(throws: (any Error).self) {
                    try archive.save(from: work, episode: false, complete: false)
                }
                try files.removeItem(at: archive.directory)
                #expect(throws: (any Error).self) {
                    try archive.save(from: work, episode: false, complete: true)
                }
            }
        }

        @Test func episodeArchiveRefusesRedirectedDownloads() throws {
            try withWorkspace { work, archive in
                try files.createSymbolicLink(
                    at: work.appendingPathComponent("complete"),
                    withDestinationURL: work
                )
                #expect(throws: RecordingStoreError.self) {
                    try archive.save(from: work, episode: true, complete: false)
                }
            }
        }

        @Test func retirementValidatesAllEntriesBeforeRemovingOwnedData() throws {
            try withWorkspace { work, archive in
                let journal = work.appendingPathComponent("journal")
                try files.createDirectory(at: journal, withIntermediateDirectories: false)
                try files.createDirectory(at: archive.directory, withIntermediateDirectories: true)
                let state = journal.appendingPathComponent("state.json")
                try Data("private checkpoint".utf8).write(to: state)
                #expect(throws: RecordingStoreError.self) {
                    try archive.retire(journal, expecting: .retained)
                }
                let name = "00000000000000000001.wdr"
                let segment = journal.appendingPathComponent(name)
                let bytes = Data([2, 0, 1, 0])
                try bytes.write(to: segment)
                #expect(throws: RecordingStoreError.self) {
                    try archive.retire(journal, expecting: .drained)
                }
                let link = journal.appendingPathComponent("00000000000000000002.wdr")
                try files.createSymbolicLink(at: link, withDestinationURL: state)
                #expect(throws: RecordingStoreError.self) {
                    try archive.retire(journal, expecting: .preserve)
                }
                try files.removeItem(at: link)
                #expect(try Data(contentsOf: segment) == bytes)
                try archive.retire(journal, expecting: .retained)
                #expect(try files.contentsOfDirectory(atPath: archive.directory.path) == [name])
                #expect(
                    try Data(contentsOf: archive.directory.appendingPathComponent(name)) == bytes
                )
                try files.createDirectory(at: journal, withIntermediateDirectories: false)
                try Data().write(to: state)
                try archive.retire(journal, expecting: .drained)
                try archive.retire(journal, expecting: .preserve)
                #expect(throws: RecordingStoreError.self) {
                    try archive.retire(journal, expecting: .drained)
                }
            }
        }
    }
#endif
