import Foundation

#if os(Linux)
    import CSQLite

    /// Reads the public rosbag2 SQLite recording without relying on a Python sidecar.
    enum ROS2BagReader {
        struct Invalid: Error, CustomStringConvertible {
            let description: String
            init(_ text: String) { description = text }
        }

        private struct Topic {
            let id: Int64
            let name: String
            let type: String
            let format: String
        }

        private struct Image {
            let topic: String
            let frameID: String
            let seconds: Int32
            let nanoseconds: UInt32
            let width: UInt32
            let height: UInt32
            let step: UInt32
            let encoding: String
            let endian: UInt8
            let arrival: Int64
            let plane: Data
        }

        static func output(from directory: URL) throws -> Data {
            let files = try FileManager.default.contentsOfDirectory(
                at: directory,
                includingPropertiesForKeys: [.isRegularFileKey, .fileSizeKey],
                options: [.skipsHiddenFiles]
            ).filter { $0.pathExtension == "db3" }
            guard files.count == 1, let file = files.first else {
                throw Invalid("Expected one rosbag SQLite database")
            }
            let values = try files[0].resourceValues(forKeys: [.isRegularFileKey, .fileSizeKey])
            guard values.isRegularFile == true, let size = values.fileSize, size > 0 else {
                throw Invalid("Rosbag database is not a nonempty regular file")
            }

            var handle: OpaquePointer?
            let opened = sqlite3_open_v2(file.path, &handle, SQLITE_OPEN_READONLY, nil)
            guard opened == SQLITE_OK, let handle else {
                let message = handle.map { String(cString: sqlite3_errmsg($0)) } ?? "open failed"
                if let handle { sqlite3_close(handle) }
                throw Invalid("Cannot open rosbag database: " + message)
            }
            defer { sqlite3_close(handle) }

            let topics = try readTopics(handle)
            let byID = Dictionary(uniqueKeysWithValues: topics.map { ($0.id, $0) })
            // rosbag2's SQLite storage orders records by timestamp then insertion ID.
            let query = """
                SELECT messages.topic_id, messages.data, messages.timestamp
                FROM messages JOIN topics ON topics.id = messages.topic_id
                ORDER BY messages.timestamp, messages.id
                """
            let records = try rows(handle, sql: query) { statement -> Image in
                let id = sqlite3_column_int64(statement, 0)
                guard let topic = byID[id] else {
                    throw Invalid("Bag message has an unknown topic")
                }
                guard topic.type == "sensor_msgs/msg/Image", topic.format == "cdr" else {
                    throw Invalid("Bag contains an unsupported message type or serialization")
                }
                let length = Int(sqlite3_column_bytes(statement, 1))
                guard length >= 4, let pointer = sqlite3_column_blob(statement, 1) else {
                    throw Invalid("Bag contains an empty serialized message")
                }
                let payload = Data(bytes: pointer, count: length)
                return try decodeImage(
                    payload,
                    topic: topic.name,
                    arrival: sqlite3_column_int64(statement, 2)
                )
            }

            let topicRow: [String: Any] = ["topics": topics.map { [$0.name, $0.type, $0.format] }]
            var output = Data()
            output.append(try line(topicRow))
            for record in records {
                output.append(
                    try line([
                        "topic": record.topic,
                        "arrival": record.arrival,
                        "frameID": record.frameID,
                        "seconds": record.seconds,
                        "nanoseconds": record.nanoseconds,
                        "width": record.width,
                        "height": record.height,
                        "step": record.step,
                        "encoding": record.encoding,
                        "endian": record.endian,
                        "plane": record.plane.base64EncodedString(),
                    ])
                )
            }
            output.append(try line(["count": records.count]))
            return output
        }

        private static func readTopics(_ database: OpaquePointer) throws -> [Topic] {
            try rows(
                database,
                sql: "SELECT id, name, type, serialization_format FROM topics ORDER BY id"
            ) { statement in
                guard let name = sqlite3_column_text(statement, 1),
                    let type = sqlite3_column_text(statement, 2),
                    let format = sqlite3_column_text(statement, 3)
                else {
                    throw Invalid("Bag topic has missing metadata")
                }
                return Topic(
                    id: sqlite3_column_int64(statement, 0),
                    name: String(cString: name),
                    type: String(cString: type),
                    format: String(cString: format)
                )
            }
        }

        private static func rows<Value>(
            _ database: OpaquePointer,
            sql: String,
            decode: (OpaquePointer) throws -> Value
        ) throws -> [Value] {
            var statement: OpaquePointer?
            guard sqlite3_prepare_v2(database, sql, -1, &statement, nil) == SQLITE_OK,
                let statement
            else {
                throw Invalid(
                    "Cannot prepare rosbag query: " + String(cString: sqlite3_errmsg(database))
                )
            }
            defer { sqlite3_finalize(statement) }
            var values: [Value] = []
            while true {
                let result = sqlite3_step(statement)
                if result == SQLITE_DONE { return values }
                guard result == SQLITE_ROW else {
                    throw Invalid(
                        "Cannot read rosbag rows: " + String(cString: sqlite3_errmsg(database))
                    )
                }
                values.append(try decode(statement))
            }
        }

        private static func line(_ value: [String: Any]) throws -> Data {
            var data = try JSONSerialization.data(withJSONObject: value, options: [.sortedKeys])
            data.append(10)
            return data
        }

        private static func decodeImage(_ data: Data, topic: String, arrival: Int64) throws -> Image
        {
            var reader = try CDR(data)
            let seconds = try reader.int32()
            let nanoseconds = try reader.uint32()
            let frameID = try reader.string()
            let height = try reader.uint32()
            let width = try reader.uint32()
            let encoding = try reader.string()
            let endian = try reader.byte()
            let step = try reader.uint32()
            let plane = try reader.sequence()
            guard reader.isAtEnd else {
                throw Invalid("Image message has trailing serialized data")
            }
            return Image(
                topic: topic,
                frameID: frameID,
                seconds: seconds,
                nanoseconds: nanoseconds,
                width: width,
                height: height,
                step: step,
                encoding: encoding,
                endian: endian,
                arrival: arrival,
                plane: plane
            )
        }

        private struct CDR {
            private let bytes: [UInt8]
            private let littleEndian: Bool
            private var offset = 4
            var isAtEnd: Bool { offset == bytes.count }

            init(_ data: Data) throws {
                bytes = Array(data)
                guard data.count >= 4, data[data.startIndex] == 0,
                    data[data.startIndex + 1] == 0 || data[data.startIndex + 1] == 1
                else {
                    throw Invalid("Unsupported CDR encapsulation")
                }
                littleEndian = data[data.startIndex + 1] == 1
            }

            mutating func byte() throws -> UInt8 { try take(1)[0] }

            mutating func int32() throws -> Int32 {
                Int32(bitPattern: try uint32())
            }

            mutating func uint32() throws -> UInt32 {
                try align(4)
                let bytes = try take(4)
                if littleEndian {
                    return UInt32(bytes[0]) | UInt32(bytes[1]) << 8 | UInt32(bytes[2]) << 16
                        | UInt32(bytes[3]) << 24
                }
                return UInt32(bytes[0]) << 24 | UInt32(bytes[1]) << 16 | UInt32(bytes[2]) << 8
                    | UInt32(bytes[3])
            }

            mutating func string() throws -> String {
                let length = Int(try uint32())
                guard length > 0 else { throw Invalid("CDR string is empty") }
                let value = try take(length)
                guard value.last == 0, let text = String(bytes: value.dropLast(), encoding: .utf8)
                else {
                    throw Invalid("CDR string is not NUL-terminated UTF-8")
                }
                return text
            }

            mutating func sequence() throws -> Data {
                let length = Int(try uint32())
                return Data(try take(length))
            }

            private mutating func align(_ boundary: Int) throws {
                let aligned = (offset + boundary - 1) & ~(boundary - 1)
                guard aligned <= bytes.count else { throw Invalid("Truncated CDR alignment") }
                offset = aligned
            }

            private mutating func take(_ length: Int) throws -> [UInt8] {
                guard length >= 0, length <= bytes.count - offset else {
                    throw Invalid("Truncated CDR message")
                }
                defer { offset += length }
                return Array(bytes[offset..<(offset + length)])
            }
        }
    }
#endif
