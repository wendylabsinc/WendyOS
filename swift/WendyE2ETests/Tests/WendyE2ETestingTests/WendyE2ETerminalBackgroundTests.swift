#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting

    @Suite struct WendyE2ETerminalBackgroundTests {
        private func highlighted(_ screen: WendyE2ETerminalScreen, rows: [Int]) throws -> [Int] {
            var result: [Int] = []
            for row in rows {
                for column in 0..<screen.columns {
                    if try screen.hasExplicitBackground(row: row, column: column) {
                        result.append(row)
                        break
                    }
                }
            }
            return result
        }

        @Test func `identical text distinguishes service group zero and two highlighted rows`()
            throws
        {
            func render(_ selected: Set<Int>) throws -> WendyE2ETerminalScreen {
                var screen = try WendyE2ETerminalScreen(rows: 3, columns: 24)
                for (row, label) in ["app [group]", "  ↳ web"].enumerated() {
                    _ = try screen.feed(
                        Array(
                            "\u{1b}[\(row + 1);1H\(selected.contains(row) ? "\u{1b}[48;5;237m" : "")\(label)\u{1b}[0m"
                                .utf8
                        )
                    )
                }
                return screen
            }
            let group = try render([0])
            let service = try render([1])
            let zero = try render([])
            let two = try render([0, 1])
            #expect(
                group.display == service.display && service.display == zero.display
                    && zero.display == two.display
            )
            #expect(try highlighted(group, rows: [0, 1]) == [0])
            #expect(try highlighted(service, rows: [0, 1]) == [1])
            #expect(try highlighted(zero, rows: [0, 1]).isEmpty)
            #expect(try highlighted(two, rows: [0, 1]) == [0, 1])
        }

        @Test func `reset overwrite and erase update only the affected cell backgrounds`() throws {
            var screen = try WendyE2ETerminalScreen(rows: 2, columns: 8)
            _ = try screen.feed(Array("\u{1b}[41mABC\u{1b}[0mD".utf8))
            #expect(try screen.hasExplicitBackground(row: 0, column: 0))
            #expect(try screen.hasExplicitBackground(row: 0, column: 2))
            #expect(try !screen.hasExplicitBackground(row: 0, column: 3))
            _ = try screen.feed(Array("\rA".utf8))
            #expect(try !screen.hasExplicitBackground(row: 0, column: 0))
            #expect(try screen.hasExplicitBackground(row: 0, column: 1))
            _ = try screen.feed(Array("\u{1b}[K".utf8))
            #expect(try highlighted(screen, rows: [0, 1]).isEmpty)
            #expect(screen.display[0] == "A       ")
            _ = try screen.feed(Array("\u{1b}[48;2;0;0;0m\u{1b}[2J".utf8))
            #expect(try screen.hasExplicitBackground(row: 1, column: 7))
            _ = try screen.feed(Array("\u{1b}[49m\u{1b}[2K".utf8))
            #expect(try !screen.hasExplicitBackground(row: 0, column: 7))
            #expect(try screen.hasExplicitBackground(row: 1, column: 7))
            _ = try screen.feed(Array("\u{1b}[2J".utf8))
            #expect(try highlighted(screen, rows: [0, 1]).isEmpty)
            _ = try screen.feed(Array("\u{1b}[H\u{1b}[44m界\u{1b}[0m\u{301}".utf8))
            #expect(try screen.hasExplicitBackground(row: 0, column: 0))
            #expect(try screen.hasExplicitBackground(row: 0, column: 1))
            #expect(try !screen.hasExplicitBackground(row: 0, column: 2))
        }

        @Test func `saved cursor alternate screen resize and reset preserve rendition lifecycle`()
            throws
        {
            var screen = try WendyE2ETerminalScreen(rows: 3, columns: 6)
            _ = try screen.feed(Array("\u{1b}[44mA\u{1b}7\u{1b}[0mB\u{1b}8C".utf8))
            #expect(screen.display[0] == "AC    ")
            #expect(try screen.hasExplicitBackground(row: 0, column: 1))
            _ = try screen.feed(Array("\u{1b}[?1049h\u{1b}[0mZ\u{1b}[?1049lD".utf8))
            #expect(screen.display[0] == "ACD   ")
            #expect(try screen.hasExplicitBackground(row: 0, column: 2))
            try screen.resize(rows: 4, columns: 8)
            #expect(try screen.hasExplicitBackground(row: 0, column: 2))
            #expect(try !screen.hasExplicitBackground(row: 0, column: 7))
            #expect(try !screen.hasExplicitBackground(row: 3, column: 0))
            _ = try screen.feed(Array("\u{1b}cQ".utf8))
            #expect(screen.display[0] == "Q       ")
            #expect(try highlighted(screen, rows: Array(0..<screen.rows)).isEmpty)
            #expect(throws: WendyE2ETerminalScreenError.self) {
                try screen.hasExplicitBackground(row: -1, column: 0)
            }
            #expect(throws: WendyE2ETerminalScreenError.self) {
                try screen.hasExplicitBackground(row: 0, column: 8)
            }
            #expect(throws: WendyE2ETerminalScreenError.self) {
                try screen.hasExplicitBackground(row: 4, column: 0)
            }
            var scroll = try WendyE2ETerminalScreen(rows: 2, columns: 4)
            _ = try scroll.feed(Array("\u{1b}[41mA\r\nB\r\n".utf8))
            #expect(scroll.display == ["B   ", "    "])
            #expect(try scroll.hasExplicitBackground(row: 0, column: 0))
            #expect(try scroll.hasExplicitBackground(row: 1, column: 3))
            _ = try scroll.feed(Array("\u{1b}[0m\u{1b}[H\u{1b}M".utf8))
            #expect(scroll.display == ["    ", "B   "])
            #expect(try !scroll.hasExplicitBackground(row: 0, column: 0))
            #expect(try scroll.hasExplicitBackground(row: 1, column: 0))
        }

        @Test func `foreground and underline color components cannot fabricate or reset selection`()
            throws
        {
            var screen = try WendyE2ETerminalScreen(rows: 2, columns: 8)
            _ = try screen.feed(
                Array(
                    "\u{1b}[38;2;48;49;0mA\u{1b}[48;5;0mB\u{1b}[38;5;49mC\u{1b}[58;2;49;0;48mD\u{1b}[49mE\u{1b}[104mF\u{1b}[0mG"
                        .utf8
                )
            )
            #expect(screen.display[0] == "ABCDEFG ")
            for column in [0, 4, 6, 7] {
                #expect(try !screen.hasExplicitBackground(row: 0, column: column))
            }
            for column in [1, 2, 3, 5] {
                #expect(try screen.hasExplicitBackground(row: 0, column: column))
            }
        }

        @Test func `malformed and unsupported color input throws instead of inventing selection`()
            throws
        {
            for control in ["48", "48;5", "48;2;1;2", "48;5;256", "48;1;4", "38;2;256;0;0"] {
                var screen = try WendyE2ETerminalScreen(rows: 2, columns: 8)
                #expect(throws: WendyE2ETerminalScreenError.self) {
                    try screen.feed(Array("\u{1b}[\(control)m".utf8))
                }
            }
        }

        @Test(
            .enabled(
                if: ProcessInfo.processInfo.environment["WENDY_E2E_TERMINAL_SELECTION_DIRECTORY"]
                    != nil
            )
        )
        func `retained top renders preserve text and distinguish real service and group selection`()
            throws
        {
            let directory = URL(
                fileURLWithPath: try #require(
                    ProcessInfo.processInfo.environment["WENDY_E2E_TERMINAL_SELECTION_DIRECTORY"]
                )
            )
            var rendered: [String: WendyE2ETerminalScreen] = [:]
            var frames: [String: [UInt8]] = [:]
            let expression = try NSRegularExpression(pattern: "\u{1b}\\[[0-9;]*m")
            for name in ["header", "service"] {
                let raw = try String(
                    contentsOf: directory.appendingPathComponent(name + ".ansi"),
                    encoding: .utf8
                )
                // These retained files are topModel.View strings (360x22), not
                // PTY bytes. Apply the renderer's newline-to-CRLF output step.
                try #require(!raw.contains("\r"))
                let terminal = raw.replacingOccurrences(of: "\n", with: "\r\n")
                let stripped = expression.stringByReplacingMatches(
                    in: terminal,
                    range: NSRange(terminal.startIndex..., in: terminal),
                    withTemplate: ""
                )
                let bytes = Array(terminal.utf8)
                frames[name] = bytes
                var whole = try WendyE2ETerminalScreen(rows: 22, columns: 360)
                _ = try whole.feed(bytes)
                var plain = try WendyE2ETerminalScreen(rows: 22, columns: 360)
                _ = try plain.feed(Array(stripped.utf8))
                #expect(whole.display == plain.display)
                let group = try #require(
                    whole.display.firstIndex {
                        $0.contains("e2e-00000000-0000-4000-8000-000000000001 [group]")
                    }
                )
                let service = try #require(whole.display.firstIndex { $0.contains("↳ web") })
                let targetRows = [group, service]
                #expect(
                    try highlighted(whole, rows: targetRows) == [name == "header" ? group : service]
                )
                #expect(try highlighted(plain, rows: targetRows).isEmpty)
                for size in [1, 7] {
                    var streamed = try WendyE2ETerminalScreen(rows: 22, columns: 360)
                    for offset in stride(from: 0, to: bytes.count, by: size) {
                        _ = try streamed.feed(
                            Array(bytes[offset..<min(offset + size, bytes.count)])
                        )
                    }
                    #expect(streamed.display == whole.display)
                    for row in 0..<whole.rows {
                        for column in 0..<whole.columns {
                            #expect(
                                try streamed.hasExplicitBackground(row: row, column: column)
                                    == whole.hasExplicitBackground(row: row, column: column)
                            )
                        }
                    }
                }
                rendered[name] = whole
                if let output = ProcessInfo.processInfo.environment[
                    "WENDY_E2E_TERMINAL_REPLAY_RESULT_DIRECTORY"
                ] {
                    let destination = URL(fileURLWithPath: output)
                    try FileManager.default.createDirectory(
                        at: destination,
                        withIntermediateDirectories: true
                    )
                    try Data(whole.text.utf8).write(
                        to: destination.appendingPathComponent(name + ".text")
                    )
                    let facts: [String: Any] = [
                        "input": name, "groupRow": group, "serviceRow": service,
                        "highlightedRows": try highlighted(whole, rows: targetRows),
                    ]
                    try JSONSerialization.data(withJSONObject: facts, options: [.sortedKeys]).write(
                        to: destination.appendingPathComponent(name + ".selection.json")
                    )
                }
            }
            var group = try #require(rendered["header"])
            let service = try #require(rendered["service"])
            #expect(group.display == service.display)
            let groupRow = try #require(
                group.display.firstIndex {
                    $0.contains("e2e-00000000-0000-4000-8000-000000000001 [group]")
                }
            )
            let serviceRow = try #require(group.display.firstIndex { $0.contains("↳ web") })
            var repainted = group
            _ = try repainted.feed(Array("\u{1b}[H".utf8) + #require(frames["service"]))
            #expect(repainted.display == service.display)
            #expect(try highlighted(repainted, rows: [groupRow, serviceRow]) == [serviceRow])
            _ = try repainted.feed(Array("\u{1b}[H".utf8) + #require(frames["header"]))
            #expect(repainted.display == group.display)
            #expect(try highlighted(repainted, rows: [groupRow, serviceRow]) == [groupRow])
            _ = try group.feed(
                Array(
                    "\u{1b}[\(serviceRow + 1);1H\u{1b}[48;5;237m\(group.display[serviceRow])\u{1b}[0m"
                        .utf8
                )
            )
            #expect(group.display == service.display)
            #expect(
                try highlighted(group, rows: [groupRow, serviceRow]) == [groupRow, serviceRow]
            )
        }
    }
#endif
