#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting

    @Suite struct WendyE2ETerminalScreenTests {
        @Test func `observes repaint instead of old transcript text`() throws {
            var screen = try WendyE2ETerminalScreen(rows: 4, columns: 20)
            _ = try screen.feed(Array("Old ready\r\nstatus".utf8))
            _ = try screen.feed(Array("\u{1b}[2J\u{1b}[HNew frame\u{1b}[3;2Hrunning".utf8))
            #expect(
                screen.display == [
                    "New frame           ", "                    ", " running            ",
                    "                    ",
                ]
            )
            #expect(!screen.text.contains("ready") && screen.text.contains("running"))
        }
        @Test func `query replies use the current screen cursor across split input`() throws {
            var screen = try WendyE2ETerminalScreen(rows: 48, columns: 128)
            var replies: [[UInt8]] = []
            for byte in Array("\u{1b}[4;8H\u{1b}[6n\u{1b}[5n\u{1b}[c\u{1b}]11;?\u{1b}\\".utf8) {
                replies += try screen.feed([byte])
            }
            #expect(
                replies == [
                    Array("\u{1b}[4;8R".utf8), Array("\u{1b}[0n".utf8), Array("\u{1b}[?1;2c".utf8),
                    Array("\u{1b}]11;rgb:0000/0000/0000\u{7}".utf8),
                ]
            )
            #expect(screen.x == 7 && screen.y == 3 && screen.display.count == 48)
        }
        @Test func `split UTF8 keeps wide and combining cell widths`() throws {
            var screen = try WendyE2ETerminalScreen(rows: 2, columns: 12)
            for byte in Array("é界e\u{301}─".utf8) { _ = try screen.feed([byte]) }
            #expect(screen.x == 5)
            #expect(screen.display[0] == "é界e\u{301}─       ")
        }
        @Test func `erase line and cursor operations observe the latest frame`() throws {
            var screen = try WendyE2ETerminalScreen(rows: 3, columns: 8)
            _ = try screen.feed(Array("abcdef\rXY\u{1b}[K\u{1b}[s\u{1b}[3;8HZ\u{1b}[u!".utf8))
            #expect(screen.display == ["XY!     ", "        ", "       Z"])
            _ = try screen.feed(Array("\u{1b}[1G\u{1b}[2X".utf8))
            #expect(screen.display[0] == "  !     ")
        }
        @Test func `scrolling stays within margins and reverse index restores a blank row`() throws
        {
            var screen = try WendyE2ETerminalScreen(rows: 4, columns: 4)
            _ = try screen.feed(Array("A\r\nB\r\nC\r\nD\u{1b}[2;3r\u{1b}[3;1H\n".utf8))
            #expect(screen.display == ["A   ", "C   ", "    ", "D   "])
            _ = try screen.feed(Array("\u{1b}[2;1H\u{1b}M".utf8))
            #expect(screen.display == ["A   ", "    ", "C   ", "D   "])
        }
        @Test func `resize clips both screens clamps cursor and blanks new cells`() throws {
            var screen = try WendyE2ETerminalScreen(rows: 4, columns: 6)
            _ = try screen.feed(Array("main\u{1b}[?1049hother\u{1b}[4;6H\u{1b}[s".utf8))
            try screen.resize(rows: 2, columns: 3)
            #expect(screen.display == ["oth", "   "] && screen.x == 2 && screen.y == 1)
            _ = try screen.feed(Array("\u{1b}[u\u{1b}[6n".utf8))
            #expect(screen.x == 2 && screen.y == 1)
            _ = try screen.feed(Array("\u{1b}[?1049l".utf8))
            #expect(screen.display == ["mai", "   "])
            try screen.resize(rows: 3, columns: 5)
            #expect(screen.display == ["mai  ", "     ", "     "])
            _ = try screen.feed(Array("\u{1b}c".utf8))
            #expect(screen.rows == 3 && screen.columns == 5 && screen.x == 0 && screen.y == 0)
            #expect(screen.display == ["     ", "     ", "     "])
        }
        @Test func `resizing clips a wide glyph without rendering half of it`() throws {
            var screen = try WendyE2ETerminalScreen(rows: 2, columns: 5)
            _ = try screen.feed(Array("ab界".utf8))
            try screen.resize(rows: 2, columns: 3)
            #expect(screen.display[0] == "ab ")
            try screen.resize(rows: 2, columns: 5)
            #expect(screen.display[0] == "ab   ")
        }
        @Test func `invalid dimensions fail before allocation and leave resize state unchanged`()
            throws
        {
            for (rows, columns) in [(0, 80), (20, 0), (-1, 20), (Int.max, 2), (65535, 65535)] {
                #expect(throws: WendyE2ETerminalScreenError.self) {
                    try WendyE2ETerminalScreen(rows: rows, columns: columns)
                }
            }
            var screen = try WendyE2ETerminalScreen(rows: 2, columns: 4)
            _ = try screen.feed(Array("ok".utf8))
            #expect(throws: WendyE2ETerminalScreenError.self) {
                try screen.resize(rows: 0, columns: 8)
            }
            #expect(screen.rows == 2 && screen.columns == 4 && screen.display[0] == "ok  ")
        }
        @Test func `unsupported and malformed display input throws visibly`() throws {
            let inputs: [[UInt8]] = [
                [1], [0x80], [0xc0], [0xc2, 65], [0xe0, 0x80, 0x80], [0xe2, 27],
                Array("\u{1b}Z".utf8), Array("\u{1b}(0".utf8), Array("\u{1b}[1P".utf8),
                Array("\u{1b}[?999h".utf8), Array("\u{1b}[4h".utf8), Array("\u{1b}[4J".utf8),
                Array("\u{1b}[3;2r".utf8), Array("\u{1b}[1000001A".utf8),
                Array("\u{1b}[?2J".utf8), Array("\u{1b}[>1H".utf8),
                [27, 93] + Array(repeating: 65, count: 4096),
            ]
            for input in inputs {
                var screen = try WendyE2ETerminalScreen(rows: 3, columns: 8)
                #expect(throws: WendyE2ETerminalScreenError.self) { try screen.feed(input) }
            }
            var tiny = try WendyE2ETerminalScreen(rows: 1, columns: 1)
            #expect(throws: WendyE2ETerminalScreenError.self) { try tiny.feed(Array("界".utf8)) }
        }
        /// Replay private, retained evidence without committing runtime artifacts.
        @Test(
            .enabled(
                if: ProcessInfo.processInfo.environment["WENDY_E2E_TERMINAL_REPLAY_DIRECTORY"]
                    != nil
            ),
            arguments: ["dashboard.pty", "app-list.pty", "device-attach.pty"]
        )
        func `saved real terminal output has identical whole and streamed rendering`(
            name: String
        ) throws {
            let root = try #require(
                ProcessInfo.processInfo.environment["WENDY_E2E_TERMINAL_REPLAY_DIRECTORY"]
            )
            let data = try Data(contentsOf: URL(fileURLWithPath: root).appendingPathComponent(name))
            #expect(!data.isEmpty)
            // Use the recorded initial geometry for syntax replay. Transport resize
            // timing is exercised separately by live controls and consumers.
            var streamed = try WendyE2ETerminalScreen(rows: 22, columns: 360)
            var replies: [[UInt8]] = []
            var sawVisibleFrame = false
            for (offset, byte) in data.enumerated() {
                do { replies += try streamed.feed([byte]) } catch {
                    Issue.record("\(name) byte \(offset): \(error)")
                    throw error
                }
                sawVisibleFrame =
                    sawVisibleFrame || streamed.text.contains(where: { !$0.isWhitespace })
            }
            var whole = try WendyE2ETerminalScreen(rows: 22, columns: 360)
            #expect(try whole.feed(Array(data)) == replies)
            #expect(
                whole.display == streamed.display && whole.x == streamed.x && whole.y == streamed.y
            )
            #expect(sawVisibleFrame)
            if let output = ProcessInfo.processInfo.environment[
                "WENDY_E2E_TERMINAL_REPLAY_RESULT_DIRECTORY"
            ] {
                try FileManager.default.createDirectory(
                    atPath: output,
                    withIntermediateDirectories: true
                )
                let result: [String: Any] = [
                    "input": name, "bytes": data.count, "replies": replies.count,
                    "wholeAndStreamedEqual": true, "sawVisibleFrame": sawVisibleFrame,
                    "cursorX": whole.x, "cursorY": whole.y,
                ]
                try JSONSerialization.data(
                    withJSONObject: result,
                    options: [.sortedKeys, .prettyPrinted]
                )
                .write(to: URL(fileURLWithPath: output).appendingPathComponent(name + ".json"))
            }
        }
    }
#endif
