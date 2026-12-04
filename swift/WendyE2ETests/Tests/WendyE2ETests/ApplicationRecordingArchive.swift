#if os(macOS) || os(Linux)
    import Foundation
    #if os(Linux)
        import Glibc
    #else
        import Darwin
    #endif

    struct RecordingStoreError: Error, CustomStringConvertible {
        let description: String
        init(_ message: String) { description = message }
    }

    /// Copy operator-visible files before allowing the fixture to retire its private journal.
    struct ApplicationRecordingArchive {
        let directory: URL
        private let files = FileManager.default

        static func type(of url: URL) throws -> FileAttributeType? {
            do {
                let attrs = try FileManager.default.attributesOfItem(atPath: url.path)
                return attrs[.type] as? FileAttributeType
            } catch let error as CocoaError
                where error.code == .fileReadNoSuchFile || error.code == .fileNoSuchFile
            {
                return nil
            }
        }

        private func copy(_ source: URL, to destination: URL) throws {
            guard try Self.type(of: source) == .typeRegular else {
                throw RecordingStoreError("Unexpected recording evidence type: \(source.path)")
            }
            try files.copyItem(at: source, to: destination)
            guard files.contentsEqual(atPath: source.path, andPath: destination.path) else {
                throw RecordingStoreError("Evidence copy differs: \(source.path)")
            }
        }

        func save(from work: URL, episode: Bool, complete: Bool) throws {
            let parent = directory.deletingLastPathComponent()
            try files.createDirectory(at: parent, withIntermediateDirectories: true)
            guard parent.resolvingSymlinksInPath().path == parent.path else {
                throw RecordingStoreError("Redirected recording export directory")
            }
            try files.createDirectory(at: directory, withIntermediateDirectories: false)
            var names: Set<String> = ["first.json", "newest.json"]
            if episode {
                names.formUnion([
                    "campaign.yaml", "inspected.json", "download.json",
                    "complete/manifest.json", "complete/records.wdr", "complete/telemetry.jsonl",
                ])
                func collect(_ relative: String) throws {
                    let folder = work.appendingPathComponent(relative)
                    guard try Self.type(of: folder) == .typeDirectory else {
                        throw RecordingStoreError("Unexpected episode directory: \(folder.path)")
                    }
                    for name in try files.contentsOfDirectory(atPath: folder.path) {
                        let child = relative + "/" + name
                        switch try Self.type(of: work.appendingPathComponent(child)) {
                        case .typeDirectory: try collect(child)
                        case .typeRegular: names.insert(child)
                        default:
                            throw RecordingStoreError("Unexpected episode evidence type: \(child)")
                        }
                    }
                }
                if try Self.type(of: work.appendingPathComponent("complete")) != nil {
                    try collect("complete")
                }
            } else {
                names.formUnion(["plain.wdr", "reclaimed.wdr", "after-removal.wdr", "final.wdr"])
            }
            for name in names.sorted() {
                let source = work.appendingPathComponent(name)
                if !complete, try Self.type(of: source) == nil { continue }
                let destination = directory.appendingPathComponent(name)
                try files.createDirectory(
                    at: destination.deletingLastPathComponent(),
                    withIntermediateDirectories: true
                )
                try copy(source, to: destination)
            }
        }

        enum Journal { case drained, retained, preserve }

        func retire(_ journal: URL, expecting state: Journal) throws {
            guard let type = try Self.type(of: journal) else {
                if state == .preserve { return }
                throw RecordingStoreError("Missing recording journal")
            }
            guard type == .typeDirectory, journal.resolvingSymlinksInPath().path == journal.path,
                directory.resolvingSymlinksInPath().path == directory.path,
                try Self.type(of: directory) == .typeDirectory
            else {
                throw RecordingStoreError("Redirected recording journal or archive")
            }
            let entries = try files.contentsOfDirectory(atPath: journal.path)
            var hasRecord = false
            for name in entries {
                let item = journal.appendingPathComponent(name)
                guard try Self.type(of: item) == .typeRegular else {
                    throw RecordingStoreError("Unexpected journal entry: \(name)")
                }
                if name == "state.json" { continue }
                guard name.utf8.count == 24, name.hasSuffix(".wdr"),
                    name.utf8.prefix(20).allSatisfy({ (48...57).contains($0) })
                else {
                    throw RecordingStoreError("Unexpected journal file: \(name)")
                }
                let attrs = try files.attributesOfItem(atPath: item.path)
                if let size = attrs[.size] as? NSNumber, size.uint64Value > 0 { hasRecord = true }
            }
            if state == .drained && entries != ["state.json"] {
                throw RecordingStoreError("Drained journal must contain only state.json")
            }
            if state == .retained && !hasRecord {
                throw RecordingStoreError("Missing retained record")
            }
            // state.json contains private checkpoint credentials. Only the WDR segments leave the store.
            for name in entries where name != "state.json" {
                try copy(
                    journal.appendingPathComponent(name),
                    to: directory.appendingPathComponent(name)
                )
            }
            for name in entries {
                guard unlink(journal.appendingPathComponent(name).path) == 0 else {
                    throw POSIXError(.init(rawValue: errno) ?? .EIO)
                }
            }
            guard rmdir(journal.path) == 0 else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
        }
    }
#endif
