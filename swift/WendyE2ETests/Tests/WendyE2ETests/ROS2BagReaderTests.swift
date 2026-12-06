#if os(Linux)
    import CSQLite
    import Foundation
    import Testing

    @Suite(.serialized)
    struct ROS2BagReaderTests {
        @Test func readsSQLiteTopicAndImageRowsInArrivalOrder() throws {
            let directory = FileManager.default.temporaryDirectory
                .appendingPathComponent("ros2-bag-reader-" + UUID().uuidString)
            try FileManager.default.createDirectory(
                at: directory,
                withIntermediateDirectories: false
            )
            defer { try? FileManager.default.removeItem(at: directory) }
            let database = directory.appendingPathComponent("recording_0.db3")
            var handle: OpaquePointer?
            #expect(sqlite3_open(database.path, &handle) == SQLITE_OK)
            let db = try #require(handle)
            defer { if let handle { sqlite3_close(handle) } }
            try execute(
                db,
                """
                CREATE TABLE topics(id INTEGER PRIMARY KEY, name TEXT, type TEXT, serialization_format TEXT);
                CREATE TABLE messages(id INTEGER PRIMARY KEY, topic_id INTEGER, timestamp INTEGER, data BLOB);
                INSERT INTO topics VALUES(9, '/camera/image_raw', 'sensor_msgs/msg/Image', 'cdr');
                """
            )
            let payload = cdrImage(frame: "camera", seconds: 12, nanoseconds: 34)
            let hex = payload.map { String(format: "%02x", $0) }.joined()
            try execute(db, "INSERT INTO messages VALUES(42, 9, 123456, X'\(hex)');")
            sqlite3_close(db)
            handle = nil

            let output = try ROS2BagReader.output(from: directory)
            let rows = try output.split(separator: 10).map { line in
                try #require(JSONSerialization.jsonObject(with: Data(line)) as? [String: Any])
            }
            #expect(rows.count == 3)
            #expect(
                (rows[0]["topics"] as? [[String]]) == [
                    ["/camera/image_raw", "sensor_msgs/msg/Image", "cdr"]
                ]
            )
            #expect(rows[1]["topic"] as? String == "/camera/image_raw")
            #expect(rows[1]["frameID"] as? String == "camera")
            #expect(rows[1]["seconds"] as? Int == 12)
            #expect(rows[1]["nanoseconds"] as? Int == 34)
            #expect(rows[1]["arrival"] as? Int == 123456)
            #expect(
                Data(base64Encoded: try #require(rows[1]["plane"] as? String)) == Data([1, 2, 3])
            )
            #expect(rows[2]["count"] as? Int == 1)
        }

        @Test func refusesUnsupportedTopicsAndMalformedCdr() throws {
            let directory = FileManager.default.temporaryDirectory
                .appendingPathComponent("ros2-bag-reader-" + UUID().uuidString)
            try FileManager.default.createDirectory(
                at: directory,
                withIntermediateDirectories: false
            )
            defer { try? FileManager.default.removeItem(at: directory) }
            let database = directory.appendingPathComponent("recording_0.db3")
            try makeDatabase(
                database,
                topicType: "std_msgs/msg/String",
                payload: Data([0, 1, 0, 0])
            )
            #expect(throws: ROS2BagReader.Invalid.self) {
                try ROS2BagReader.output(from: directory)
            }
            try FileManager.default.removeItem(at: database)
            try makeDatabase(
                database,
                topicType: "sensor_msgs/msg/Image",
                payload: Data([0, 2, 0, 0])
            )
            #expect(throws: ROS2BagReader.Invalid.self) {
                try ROS2BagReader.output(from: directory)
            }
        }

        private func makeDatabase(_ url: URL, topicType: String, payload: Data) throws {
            var handle: OpaquePointer?
            #expect(sqlite3_open(url.path, &handle) == SQLITE_OK)
            let db = try #require(handle)
            defer { sqlite3_close(db) }
            try execute(
                db,
                """
                CREATE TABLE topics(id INTEGER PRIMARY KEY, name TEXT, type TEXT, serialization_format TEXT);
                CREATE TABLE messages(id INTEGER PRIMARY KEY, topic_id INTEGER, timestamp INTEGER, data BLOB);
                INSERT INTO topics VALUES(3, '/camera/image_raw', '\(topicType)', 'cdr');
                """
            )
            let hex = payload.map { String(format: "%02x", $0) }.joined()
            try execute(db, "INSERT INTO messages VALUES(4, 3, 10, X'\(hex)');")
        }

        private func execute(_ db: OpaquePointer, _ sql: String) throws {
            var error: UnsafeMutablePointer<CChar>?
            guard sqlite3_exec(db, sql, nil, nil, &error) == SQLITE_OK else {
                let message =
                    error.map { String(cString: $0) } ?? String(cString: sqlite3_errmsg(db))
                sqlite3_free(error)
                throw ROS2BagReader.Invalid(message)
            }
        }

        private func cdrImage(frame: String, seconds: UInt32, nanoseconds: UInt32) -> Data {
            var data = Data([0, 1, 0, 0])
            append(seconds, to: &data)
            append(nanoseconds, to: &data)
            append(frame, to: &data)
            append(240, to: &data)
            append(320, to: &data)
            append("mono8", to: &data)
            data.append(0)
            while data.count.isMultiple(of: 4) == false { data.append(0) }
            append(320, to: &data)
            append(3, to: &data)
            data.append(contentsOf: [1, 2, 3])
            return data
        }

        private func append(_ value: UInt32, to data: inout Data) {
            while data.count.isMultiple(of: 4) == false { data.append(0) }
            data.append(contentsOf: [
                UInt8(truncatingIfNeeded: value), UInt8(truncatingIfNeeded: value >> 8),
                UInt8(truncatingIfNeeded: value >> 16), UInt8(truncatingIfNeeded: value >> 24),
            ])
        }

        private func append(_ value: String, to data: inout Data) {
            let bytes = Array(value.utf8) + [0]
            append(UInt32(bytes.count), to: &data)
            data.append(contentsOf: bytes)
        }
    }
#endif
