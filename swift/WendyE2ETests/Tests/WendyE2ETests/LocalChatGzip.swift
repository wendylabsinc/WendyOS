#if os(Linux) || os(macOS)
    import CLocalChatPlatform
    import Foundation

    extension LocalChatWire {
        /// Decode the captured gzip entity without requiring EOF on an interrupted stream.
        static func gunzip(_ input: Data, partial: Bool) throws -> Data {
            var stream = z_stream()
            let initialized = inflateInit2_(
                &stream,
                16 + MAX_WBITS,
                zlibVersion(),
                Int32(MemoryLayout<z_stream>.size)
            )
            try require(initialized == Z_OK, "Could not initialize captured gzip decoding")
            defer { inflateEnd(&stream) }
            return try input.withUnsafeBytes { source in
                stream.next_in = UnsafeMutablePointer(
                    mutating: source.bindMemory(to: Bytef.self).baseAddress
                )
                stream.avail_in = uInt(input.count)
                var result = Data()
                var status: Int32 = Z_OK
                repeat {
                    var output = [UInt8](repeating: 0, count: 65_536)
                    let produced = output.withUnsafeMutableBytes { destination in
                        stream.next_out = destination.bindMemory(to: Bytef.self).baseAddress
                        stream.avail_out = uInt(destination.count)
                        status = inflate(&stream, Z_NO_FLUSH)
                        return destination.count - Int(stream.avail_out)
                    }
                    try require(
                        status == Z_OK || status == Z_STREAM_END || status == Z_BUF_ERROR,
                        "Invalid captured gzip entity"
                    )
                    result.append(contentsOf: output.prefix(produced))
                    try require(
                        result.count <= 64 << 20,
                        "Captured gzip entity exceeded output bound"
                    )
                    if status == Z_STREAM_END { break }
                    if produced == 0 && stream.avail_in == 0 { break }
                    try require(status != Z_BUF_ERROR, "Captured gzip decoder made no progress")
                } while true
                try require(partial || status == Z_STREAM_END, "Incomplete captured gzip entity")
                return result
            }
        }
    }

#endif
