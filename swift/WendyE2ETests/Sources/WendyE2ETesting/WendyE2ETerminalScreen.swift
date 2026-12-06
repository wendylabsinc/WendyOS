#if os(Linux) || os(macOS)
    import CWendyProcess
    import Foundation

    public struct WendyE2ETerminalScreenError: Error, Sendable, Equatable, CustomStringConvertible {
        public let description: String
    }

    /// A bounded terminal display observer extracted from the real Local Chat fixture.
    /// Unsupported display controls fail rather than manufacturing a ready/complete frame.
    public struct WendyE2ETerminalScreen: Sendable {
        public private(set) var rows: Int
        public private(set) var columns: Int
        public private(set) var x = 0
        public private(set) var y = 0
        private struct Cell: Sendable {
            var text: String
            var explicitBackground = false
        }
        private var cells: [[Cell]]
        private var backgroundIsExplicit = false
        private var savedCursor = (0, 0, false)
        private var mainScreen: [[Cell]]?
        private var mainCursor: (Int, Int, Bool)?
        // A full last cell defers wrapping; x remains the actual visible column.
        private var pendingWrap = false
        private var region: (Int, Int)
        private var escape: [UInt8] = []
        private var utf8: [UInt8] = []
        private var utf8Length = 0
        private var wrap = true
        private var replies: [[UInt8]] = []

        public var display: [String] { cells.map { $0.map(\.text).joined() } }

        public var text: String { display.joined(separator: "\n") }

        /// Zero-based cell rendition: an explicitly assigned SGR background,
        /// including spaces and wide-character continuation cells. No palette
        /// or foreground/inverse-style interpretation is exposed.
        public func hasExplicitBackground(row: Int, column: Int) throws -> Bool {
            try Self.require(
                (0..<rows).contains(row) && (0..<columns).contains(column),
                "Terminal cell outside display"
            )
            return cells[row][column].explicitBackground
        }

        public init(rows: Int, columns: Int) throws {
            try Self.validate(rows: rows, columns: columns)
            self.rows = rows
            self.columns = columns
            self.cells = Array(
                repeating: Array(repeating: Cell(text: " "), count: columns),
                count: rows
            )
            self.region = (0, rows - 1)
        }

        /// Preserve the top-left overlap; new cells are blank. Reset scroll margins
        /// and clamp current/saved cursors. This does not resize a process's PTY.
        public mutating func resize(rows: Int, columns: Int) throws {
            try Self.validate(rows: rows, columns: columns)
            guard rows != self.rows || columns != self.columns else { return }
            func resized(_ source: [[Cell]]) -> [[Cell]] {
                var result = Array(
                    repeating: Array(repeating: Cell(text: " "), count: columns),
                    count: rows
                )
                for row in 0..<min(rows, self.rows) {
                    for column in 0..<min(columns, self.columns) {
                        result[row][column] = source[row][column]
                    }
                    // Clipping a wide character must not leave a half-glyph.
                    if let scalar = result[row][columns - 1].text.unicodeScalars.first,
                        scalar.value >= 128 && wendy_terminal_cell_width(scalar.value) == 2
                    {
                        result[row][columns - 1].text = " "
                    }
                }
                return result
            }
            cells = resized(cells)
            mainScreen = mainScreen.map(resized)
            self.rows = rows
            self.columns = columns
            x = min(x, columns - 1)
            y = min(y, rows - 1)
            savedCursor = (
                min(savedCursor.0, columns - 1), min(savedCursor.1, rows - 1), savedCursor.2
            )
            if let cursor = mainCursor {
                mainCursor = (min(cursor.0, columns - 1), min(cursor.1, rows - 1), cursor.2)
            }
            pendingWrap = false
            region = (0, rows - 1)
        }

        /// Returns terminal query replies for the caller to write to the real PTY.
        /// Partial UTF-8/control sequences are retained across calls.
        public mutating func feed(_ bytes: [UInt8]) throws -> [[UInt8]] {
            replies = []
            for byte in bytes {
                if !escape.isEmpty {
                    escape.append(byte)
                    try Self.require(escape.count <= 4096, "Unbounded terminal control")
                    if escape[1] == 91 {
                        if escape.count > 2 && (0x40...0x7e).contains(byte) {
                            try csi(Array(escape.dropFirst(2).dropLast()), final: byte)
                            escape = []
                        }
                    } else if escape[1] == 93 {
                        if byte == 7 || escape.suffix(2) == [27, 92] {
                            let ending = byte == 7 ? 1 : 2
                            let command = String(
                                decoding: escape.dropFirst(2).dropLast(ending),
                                as: UTF8.self
                            )
                            if command == "11;?" {
                                replies.append(Array("\u{1b}]11;rgb:0000/0000/0000\u{7}".utf8))
                            }
                            escape = []
                        }
                    } else if escape[1] == 40 || escape[1] == 41 {
                        if escape.count == 3 {
                            try Self.require(
                                byte == 66,
                                "Unsupported terminal character set"
                            )
                            escape = []
                        }
                    } else {
                        try Self.require(escape.count == 2, "Invalid terminal escape")
                        switch byte {
                        case 55: savedCursor = (x, y, backgroundIsExplicit)
                        case 56:
                            (x, y, backgroundIsExplicit) = savedCursor
                            pendingWrap = false
                        case 68: newline()
                        case 69:
                            x = 0
                            newline()
                        case 77: reverseIndex()
                        case 99:
                            // Reset terminal state, not replies already produced by this feed.
                            let generated = replies
                            self = try Self(rows: rows, columns: columns)
                            replies = generated
                        default:
                            throw WendyE2ETerminalScreenError(
                                description: "Unsupported terminal escape \(byte)"
                            )
                        }
                        escape = []
                    }
                    continue
                }
                if byte == 27 {
                    try Self.require(utf8.isEmpty, "Terminal escape interrupted UTF-8")
                    escape = [27]
                } else if byte < 32 || byte == 127 {
                    try Self.require(utf8.isEmpty, "Terminal control interrupted UTF-8")
                    switch byte {
                    case 8:
                        x = max(0, x - 1)
                        pendingWrap = false
                    case 9:
                        x = min(columns - 1, (x / 8 + 1) * 8)
                        pendingWrap = false
                    case 10, 11, 12: newline()
                    case 13:
                        x = 0
                        pendingWrap = false
                    case 0, 7, 127: break
                    default:
                        throw WendyE2ETerminalScreenError(
                            description: "Unsupported terminal control \(byte)"
                        )
                    }
                } else if byte < 128 {
                    try Self.require(utf8.isEmpty, "Invalid terminal UTF-8 sequence")
                    try put(String(Unicode.Scalar(byte)))
                } else {
                    if utf8.isEmpty {
                        switch byte {
                        case 0xc2...0xdf: utf8Length = 2
                        case 0xe0...0xef: utf8Length = 3
                        case 0xf0...0xf4: utf8Length = 4
                        default:
                            throw WendyE2ETerminalScreenError(
                                description: "Invalid terminal UTF-8 leader"
                            )
                        }
                    } else {
                        try Self.require(
                            (0x80...0xbf).contains(byte),
                            "Invalid terminal UTF-8 continuation"
                        )
                    }
                    utf8.append(byte)
                    if utf8.count == utf8Length {
                        guard let text = String(bytes: utf8, encoding: .utf8) else {
                            throw WendyE2ETerminalScreenError(
                                description: "Invalid terminal UTF-8 scalar"
                            )
                        }
                        try put(text)
                        utf8 = []
                    }
                }
            }
            return replies
        }

        private mutating func put(_ text: String) throws {
            guard let scalar = text.unicodeScalars.first else { return }
            let width = scalar.value < 128 ? 1 : Int(wendy_terminal_cell_width(scalar.value))
            try Self.require(
                (0...2).contains(width) && width <= columns,
                "Unsupported/nonprinting terminal scalar"
            )
            if width == 0 {
                if pendingWrap {
                    cells[y][x].text += text
                } else if x > 0 {
                    cells[y][x - 1].text += text
                }
                return
            }
            if pendingWrap || x + width > columns {
                if wrap {
                    x = 0
                    newline()
                } else {
                    x = columns - width
                }
            }
            cells[y][x] = Cell(text: text, explicitBackground: backgroundIsExplicit)
            if width == 2 {
                cells[y][x + 1] = Cell(text: "", explicitBackground: backgroundIsExplicit)
            }
            pendingWrap = x + width == columns
            x = min(columns - 1, x + width)
        }

        private mutating func newline() {
            pendingWrap = false
            if y == region.1 {
                cells.remove(at: region.0)
                cells.insert(Array(repeating: blankCell, count: columns), at: region.1)
            } else {
                y = min(rows - 1, y + 1)
            }
        }

        private mutating func reverseIndex() {
            pendingWrap = false
            if y == region.0 {
                cells.remove(at: region.1)
                cells.insert(Array(repeating: blankCell, count: columns), at: region.0)
            } else {
                y = max(0, y - 1)
            }
        }

        private mutating func csi(_ bytes: [UInt8], final: UInt8) throws {
            let parameterBytes = bytes.prefix { (0x30...0x3f).contains($0) }
            let intermediates = Array(bytes.dropFirst(parameterBytes.count))
            // Space-q is the existing cursor-style control. No other intermediate
            // is implemented; in particular CSI 2 SP J is not ordinary ED 2.
            try Self.require(
                intermediates.isEmpty || (final == 113 && intermediates == [32]),
                "Unsupported terminal CSI intermediate"
            )
            let parameters = String(decoding: parameterBytes, as: UTF8.self)
            let isPrivate = parameters.hasPrefix("?")
            try Self.require(
                !isPrivate || [UInt8(104), 108, 110, 99].contains(final),
                "Unsupported private terminal CSI"
            )
            try Self.require(
                !parameters.hasPrefix(">") && !parameters.hasPrefix("!"),
                "Unsupported terminal CSI modifier"
            )
            let numeric = isPrivate ? String(parameters.dropFirst()) : parameters
            let values = try numeric.split(separator: ";", omittingEmptySubsequences: false).map {
                field -> Int in
                if field.isEmpty { return 0 }
                guard field.allSatisfy({ $0.isASCII && $0.isNumber }), let value = Int(field),
                    value <= 1_000_000
                else {
                    throw WendyE2ETerminalScreenError(
                        description: "Invalid or oversized terminal parameter"
                    )
                }
                return value
            }
            func value(_ index: Int = 0, default fallback: Int = 1) -> Int {
                index < values.count && values[index] != 0 ? values[index] : fallback
            }
            let command = Character(Unicode.Scalar(final))
            switch command {
            case "H", "f", "A", "B", "e", "C", "a", "D", "E", "F", "G", "`", "d", "u", "r":
                pendingWrap = false
            default: break
            }
            switch command {
            case "H", "f":
                y = min(rows - 1, max(0, value() - 1))
                x = min(columns - 1, max(0, value(1) - 1))
            case "A": y = max(0, y - value())
            case "B", "e": y = min(rows - 1, y + value())
            case "C", "a": x = min(columns - 1, x + value())
            case "D": x = max(0, x - value())
            case "E":
                x = 0
                y = min(rows - 1, y + value())
            case "F":
                x = 0
                y = max(0, y - value())
            case "G", "`": x = min(columns - 1, max(0, value() - 1))
            case "d": y = min(rows - 1, max(0, value() - 1))
            case "J":
                let mode = values.first ?? 0
                try Self.require((0...3).contains(mode), "Invalid terminal erase mode")
                // Mode 3 clears scrollback only; this observer stores no scrollback.
                if mode == 2 {
                    cells = Array(
                        repeating: Array(repeating: blankCell, count: columns),
                        count: rows
                    )
                } else if mode == 0 {
                    for row in y..<rows {
                        for column in (row == y ? min(x, columns) : 0)..<columns {
                            cells[row][column] = blankCell
                        }
                    }
                } else if mode == 1 {
                    for row in 0...y {
                        for column in 0..<(row == y ? min(x + 1, columns) : columns) {
                            cells[row][column] = blankCell
                        }
                    }
                }
            case "K":
                let mode = values.first ?? 0
                try Self.require(
                    (0...2).contains(mode),
                    "Invalid terminal line erase mode"
                )
                let lower = mode == 0 ? min(x, columns) : 0
                let upper = mode == 1 ? min(x + 1, columns) : columns
                for column in lower..<upper { cells[y][column] = blankCell }
            case "X":
                for column in min(x, columns)..<min(columns, x + value()) {
                    cells[y][column] = blankCell
                }
            case "s": savedCursor = (x, y, backgroundIsExplicit)
            case "u": (x, y, backgroundIsExplicit) = savedCursor
            case "r":
                let top = value() - 1
                let bottom = value(1, default: rows) - 1
                try Self.require(
                    top >= 0 && top < bottom && bottom < rows,
                    "Invalid terminal scroll region"
                )
                region = (top, bottom)
                x = 0
                y = 0
            case "h", "l":
                guard isPrivate else {
                    throw WendyE2ETerminalScreenError(
                        description: "Unsupported normal terminal mode"
                    )
                }
                let enabled = final == 104
                for mode in values {
                    switch mode {
                    case 7: wrap = enabled
                    case 47, 1047, 1049:
                        if enabled {
                            guard mainScreen == nil else { continue }
                            mainScreen = cells
                            mainCursor = mode == 1049 ? (x, y, backgroundIsExplicit) : nil
                            cells = Array(
                                repeating: Array(repeating: blankCell, count: columns),
                                count: rows
                            )
                            x = 0
                            y = 0
                            pendingWrap = false
                        } else if let saved = mainScreen {
                            cells = saved
                            mainScreen = nil
                            if mode == 1049 {
                                (x, y, backgroundIsExplicit) =
                                    mainCursor ?? (0, 0, backgroundIsExplicit)
                            } else {
                                (x, y) = (0, 0)
                            }
                            mainCursor = nil
                            pendingWrap = false
                        }
                    case 25, 1000, 1002, 1003, 1004, 1006, 2004: break
                    default:
                        throw WendyE2ETerminalScreenError(
                            description: "Unsupported private terminal mode \(mode)"
                        )
                    }
                }
            case "n":
                if value() == 6 {
                    replies.append(Array("\u{1b}[\(y + 1);\(min(x, columns - 1) + 1)R".utf8))
                } else {
                    try Self.require(value() == 5, "Unsupported terminal status query")
                    replies.append(Array("\u{1b}[0n".utf8))
                }
            case "c": replies.append(Array("\u{1b}[?1;2c".utf8))
            case "m": try sgr(values)
            case "q": break
            default:
                throw WendyE2ETerminalScreenError(description: "Unsupported terminal CSI \(final)")
            }
        }

        private var blankCell: Cell { Cell(text: " ", explicitBackground: backgroundIsExplicit) }

        private mutating func sgr(_ parameters: [Int]) throws {
            let values = parameters.isEmpty ? [0] : parameters
            var index = 0
            while index < values.count {
                switch values[index] {
                case 0, 49: backgroundIsExplicit = false
                case 40...47, 100...107: backgroundIsExplicit = true
                case 38, 48, 58:
                    // Consume foreground/underline color components too: an RGB
                    // component of 48 or 49 must not change the background.
                    let selector = values[index]
                    try Self.require(index + 1 < values.count, "Incomplete terminal color")
                    let mode = values[index + 1]
                    try Self.require(mode == 5 || mode == 2, "Unsupported terminal color mode")
                    let components = mode == 5 ? 1 : 3
                    try Self.require(
                        index + 1 + components < values.count,
                        "Incomplete terminal color"
                    )
                    try Self.require(
                        values[(index + 2)...(index + 1 + components)].allSatisfy {
                            (0...255).contains($0)
                        },
                        "Invalid terminal color component"
                    )
                    if selector == 48 { backgroundIsExplicit = true }
                    index += components + 2
                    continue
                default: break  // Other SGR styles do not assign a background.
                }
                index += 1
            }
        }

        private static func validate(rows: Int, columns: Int) throws {
            try require(
                rows > 0 && columns > 0 && rows <= Int(UInt16.max) && columns <= Int(UInt16.max)
                    && rows <= 1_048_576 / columns,
                "Invalid or oversized terminal dimensions"
            )
        }

        private static func require(_ condition: Bool, _ message: String) throws {
            guard condition else { throw WendyE2ETerminalScreenError(description: message) }
        }
    }

#endif
