#if os(Windows)
    import Foundation
    @preconcurrency import WinSDK

    enum WindowsLimitedAuthFile {
        private struct Identity: Equatable {
            let volume: DWORD
            let file: UInt64

            init(_ information: BY_HANDLE_FILE_INFORMATION) {
                volume = information.dwVolumeSerialNumber
                file = UInt64(information.nFileIndexHigh) << 32 | UInt64(information.nFileIndexLow)
            }
        }

        private enum Failure: Error {
            case missing
            case invalid
        }

        static func readRegular(_ source: URL, excluding excluded: URL?) throws -> Data {
            let handle = try open(source)
            defer { CloseHandle(handle) }
            let sourceInfo = try information(for: handle)
            guard isRegular(sourceInfo) else { throw LimitedAuthFixture.invalid }

            if let excluded,
                let excludedIdentity = try identityIfPresent(of: excluded),
                try identity(of: handle) == excludedIdentity
            {
                throw LimitedAuthFixture.invalid
            }
            return try read(handle)
        }

        static func copy(_ bytes: Data, to destination: URL, excluding protected: [URL]) throws {
            try validateDestination(destination, excluding: protected)

            let parent = destination.deletingLastPathComponent()
            try FileManager.default.createDirectory(
                at: parent,
                withIntermediateDirectories: true
            )
            let temporary = parent.appendingPathComponent(
                ".wendy-limited-auth-\(UUID().uuidString).tmp"
            )
            let handle = try create(temporary)
            var closed = false
            defer {
                if !closed { CloseHandle(handle) }
                _ = temporary.path.withCString(encodedAs: UTF16.self) { DeleteFileW($0) }
            }

            try write(bytes, to: handle)
            guard FlushFileBuffers(handle) else { throw LimitedAuthFixture.invalid }
            CloseHandle(handle)
            closed = true

            let moved = temporary.path.withCString(encodedAs: UTF16.self) { source in
                destination.path.withCString(encodedAs: UTF16.self) { target in
                    MoveFileExW(
                        source,
                        target,
                        DWORD(MOVEFILE_REPLACE_EXISTING | MOVEFILE_WRITE_THROUGH)
                    )
                }
            }
            guard moved else { throw LimitedAuthFixture.invalid }
        }

        private static func validateDestination(
            _ destination: URL,
            excluding protected: [URL]
        ) throws {
            let handle: HANDLE
            do {
                handle = try open(destination, inspectReparsePoint: true)
            } catch Failure.missing {
                return
            }
            defer { CloseHandle(handle) }

            let info = try information(for: handle)
            guard isRegular(info), info.dwFileAttributes & DWORD(FILE_ATTRIBUTE_REPARSE_POINT) == 0
            else { throw LimitedAuthFixture.invalid }
            let destinationIdentity = Identity(info)
            for url in protected {
                if let protectedIdentity = try identityIfPresent(of: url),
                    protectedIdentity == destinationIdentity
                {
                    throw LimitedAuthFixture.invalid
                }
            }
        }

        private static func identity(of url: URL) throws -> Identity {
            let handle = try open(url)
            defer { CloseHandle(handle) }
            return try identity(of: handle)
        }

        private static func identityIfPresent(of url: URL) throws -> Identity? {
            do {
                return try identity(of: url)
            } catch Failure.missing {
                return nil
            }
        }

        private static func identity(of handle: HANDLE) throws -> Identity {
            Identity(try information(for: handle))
        }

        private static func information(for handle: HANDLE) throws -> BY_HANDLE_FILE_INFORMATION {
            var result = BY_HANDLE_FILE_INFORMATION()
            guard GetFileType(handle) == DWORD(FILE_TYPE_DISK),
                GetFileInformationByHandle(handle, &result)
            else { throw LimitedAuthFixture.invalid }
            return result
        }

        private static func isRegular(_ information: BY_HANDLE_FILE_INFORMATION) -> Bool {
            information.dwFileAttributes & DWORD(FILE_ATTRIBUTE_DIRECTORY) == 0
                && information.dwFileAttributes & DWORD(FILE_ATTRIBUTE_DEVICE) == 0
        }

        private static func open(_ url: URL, inspectReparsePoint: Bool = false) throws -> HANDLE {
            var flags = DWORD(FILE_ATTRIBUTE_NORMAL)
            if inspectReparsePoint { flags |= DWORD(FILE_FLAG_OPEN_REPARSE_POINT) }
            let handle = url.path.withCString(encodedAs: UTF16.self) { path in
                CreateFileW(
                    path,
                    DWORD(GENERIC_READ) | DWORD(FILE_READ_ATTRIBUTES),
                    DWORD(FILE_SHARE_READ | FILE_SHARE_WRITE | FILE_SHARE_DELETE),
                    nil,
                    DWORD(OPEN_EXISTING),
                    flags,
                    nil
                )
            }
            guard let handle, handle != INVALID_HANDLE_VALUE else {
                let error = GetLastError()
                if error == DWORD(2) || error == DWORD(3) {
                    throw Failure.missing
                }
                throw LimitedAuthFixture.invalid
            }
            return handle
        }

        private static func create(_ url: URL) throws -> HANDLE {
            let handle = url.path.withCString(encodedAs: UTF16.self) { path in
                CreateFileW(
                    path,
                    DWORD(GENERIC_WRITE),
                    0,
                    nil,
                    DWORD(CREATE_NEW),
                    DWORD(FILE_ATTRIBUTE_TEMPORARY),
                    nil
                )
            }
            guard let handle, handle != INVALID_HANDLE_VALUE else {
                throw LimitedAuthFixture.invalid
            }
            return handle
        }

        private static func read(_ handle: HANDLE) throws -> Data {
            var data = Data()
            var buffer = [UInt8](repeating: 0, count: 64 * 1024)
            while true {
                var count: DWORD = 0
                let succeeded = buffer.withUnsafeMutableBytes { bytes in
                    ReadFile(handle, bytes.baseAddress, DWORD(bytes.count), &count, nil)
                }
                guard succeeded else { throw LimitedAuthFixture.invalid }
                if count == 0 { return data }
                data.append(contentsOf: buffer.prefix(Int(count)))
            }
        }

        private static func write(_ data: Data, to handle: HANDLE) throws {
            try data.withUnsafeBytes { bytes in
                guard let base = bytes.baseAddress else { return }
                var offset = 0
                while offset < bytes.count {
                    let length = min(bytes.count - offset, 1024 * 1024)
                    var written: DWORD = 0
                    let succeeded = WriteFile(
                        handle,
                        base.advanced(by: offset),
                        DWORD(length),
                        &written,
                        nil
                    )
                    guard succeeded, written == DWORD(length) else {
                        throw LimitedAuthFixture.invalid
                    }
                    offset += Int(written)
                }
            }
        }
    }
#endif
