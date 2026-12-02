#if os(Linux) || os(macOS)
    import CLocalChatPlatform
    import Foundation

    /// A fixed-size display observer for the real chat terminal, independent of CLI output claims.
    /// Unsupported display controls fail rather than manufacturing a ready/complete frame.
    struct LocalChatScreen {
        let rows = 48
        let columns = 128
        private(set) var x = 0
        private(set) var y = 0
        private var cells = Array(repeating: Array(repeating: " ", count: 128), count: 48)
        private var savedCursor = (0, 0)
        private var mainScreen: [[String]]?
        private var region = (0, 47)
        private var escape: [UInt8] = []
        private var utf8: [UInt8] = []
        private var utf8Length = 0
        private var wrap = true
        private var replies: [[UInt8]] = []

        var display: [String] { cells.map { $0.joined() } }

        mutating func feed(_ bytes: [UInt8]) throws -> [[UInt8]] {
            replies = []
            for byte in bytes {
                if !escape.isEmpty {
                    escape.append(byte)
                    try LocalChatWire.require(escape.count <= 4096, "Unbounded terminal control")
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
                            try LocalChatWire.require(
                                byte == 66,
                                "Unsupported terminal character set"
                            )
                            escape = []
                        }
                    } else {
                        try LocalChatWire.require(escape.count == 2, "Invalid terminal escape")
                        switch byte {
                        case 55: savedCursor = (x, y)
                        case 56: (x, y) = savedCursor
                        case 68: newline()
                        case 69:
                            x = 0
                            newline()
                        case 77: reverseIndex()
                        case 99: self = LocalChatScreen()
                        default:
                            throw LocalChatWire.Failure(
                                description: "Unsupported terminal escape \(byte)"
                            )
                        }
                        escape = []
                    }
                    continue
                }
                if byte == 27 {
                    try LocalChatWire.require(utf8.isEmpty, "Terminal escape interrupted UTF-8")
                    escape = [27]
                } else if byte < 32 || byte == 127 {
                    try LocalChatWire.require(utf8.isEmpty, "Terminal control interrupted UTF-8")
                    switch byte {
                    case 8: x = max(0, x - 1)
                    case 9: x = min(columns - 1, (x / 8 + 1) * 8)
                    case 10, 11, 12: newline()
                    case 13: x = 0
                    case 0, 7, 127: break
                    default:
                        throw LocalChatWire.Failure(
                            description: "Unsupported terminal control \(byte)"
                        )
                    }
                } else if byte < 128 {
                    try LocalChatWire.require(utf8.isEmpty, "Invalid terminal UTF-8 sequence")
                    try put(String(Unicode.Scalar(byte)))
                } else {
                    if utf8.isEmpty {
                        switch byte {
                        case 0xc2...0xdf: utf8Length = 2
                        case 0xe0...0xef: utf8Length = 3
                        case 0xf0...0xf4: utf8Length = 4
                        default:
                            throw LocalChatWire.Failure(
                                description: "Invalid terminal UTF-8 leader"
                            )
                        }
                    } else {
                        try LocalChatWire.require(
                            (0x80...0xbf).contains(byte),
                            "Invalid terminal UTF-8 continuation"
                        )
                    }
                    utf8.append(byte)
                    if utf8.count == utf8Length {
                        guard let text = String(bytes: utf8, encoding: .utf8) else {
                            throw LocalChatWire.Failure(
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
            let width = scalar.value < 128 ? 1 : Int(local_chat_cell_width(scalar.value))
            try LocalChatWire.require(
                (0...2).contains(width),
                "Unsupported/nonprinting terminal scalar"
            )
            if width == 0 {
                if x > 0 { cells[y][min(x - 1, columns - 1)] += text }
                return
            }
            if x + width > columns {
                if wrap {
                    x = 0
                    newline()
                } else {
                    x = columns - width
                }
            }
            cells[y][x] = text
            if width == 2 { cells[y][x + 1] = "" }
            x += width
        }

        private mutating func newline() {
            if y == region.1 {
                cells.remove(at: region.0)
                cells.insert(Array(repeating: " ", count: columns), at: region.1)
            } else {
                y = min(rows - 1, y + 1)
            }
        }

        private mutating func reverseIndex() {
            if y == region.0 {
                cells.remove(at: region.1)
                cells.insert(Array(repeating: " ", count: columns), at: region.0)
            } else {
                y = max(0, y - 1)
            }
        }

        private mutating func csi(_ bytes: [UInt8], final: UInt8) throws {
            let parameters = String(decoding: bytes, as: UTF8.self)
            let isPrivate = parameters.hasPrefix("?")
            let numeric = parameters.trimmingCharacters(in: CharacterSet(charactersIn: "? >!"))
            let values = try numeric.split(separator: ";", omittingEmptySubsequences: false).map {
                field -> Int in
                if field.isEmpty { return 0 }
                guard field.allSatisfy({ $0.isASCII && $0.isNumber }), let value = Int(field),
                    value <= 1_000_000
                else {
                    throw LocalChatWire.Failure(
                        description: "Invalid or oversized terminal parameter"
                    )
                }
                return value
            }
            func value(_ index: Int = 0, default fallback: Int = 1) -> Int {
                index < values.count && values[index] != 0 ? values[index] : fallback
            }
            switch Character(Unicode.Scalar(final)) {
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
                try LocalChatWire.require((0...3).contains(mode), "Invalid terminal erase mode")
                if mode >= 2 {
                    cells = Array(repeating: Array(repeating: " ", count: columns), count: rows)
                } else if mode == 0 {
                    for row in y..<rows {
                        for column in (row == y ? min(x, columns) : 0)..<columns {
                            cells[row][column] = " "
                        }
                    }
                } else {
                    for row in 0...y {
                        for column in 0..<(row == y ? min(x + 1, columns) : columns) {
                            cells[row][column] = " "
                        }
                    }
                }
            case "K":
                let mode = values.first ?? 0
                try LocalChatWire.require(
                    (0...2).contains(mode),
                    "Invalid terminal line erase mode"
                )
                let lower = mode == 0 ? min(x, columns) : 0
                let upper = mode == 1 ? min(x + 1, columns) : columns
                for column in lower..<upper { cells[y][column] = " " }
            case "X":
                for column in min(x, columns)..<min(columns, x + value()) { cells[y][column] = " " }
            case "s": savedCursor = (x, y)
            case "u": (x, y) = savedCursor
            case "r":
                let top = value() - 1
                let bottom = value(1, default: rows) - 1
                try LocalChatWire.require(
                    top >= 0 && top < bottom && bottom < rows,
                    "Invalid terminal scroll region"
                )
                region = (top, bottom)
                x = 0
                y = 0
            case "h", "l":
                guard isPrivate else {
                    throw LocalChatWire.Failure(description: "Unsupported normal terminal mode")
                }
                let enabled = final == 104
                for mode in values {
                    switch mode {
                    case 7: wrap = enabled
                    case 47, 1047, 1049:
                        if enabled {
                            if mainScreen == nil { mainScreen = cells }
                            cells = Array(
                                repeating: Array(repeating: " ", count: columns),
                                count: rows
                            )
                        } else if let saved = mainScreen {
                            cells = saved
                            mainScreen = nil
                        }
                        x = 0
                        y = 0
                    case 25, 1000, 1002, 1003, 1004, 1006, 2004: break
                    default:
                        throw LocalChatWire.Failure(
                            description: "Unsupported private terminal mode \(mode)"
                        )
                    }
                }
            case "n":
                if value() == 6 {
                    replies.append(Array("\u{1b}[\(y + 1);\(min(x, columns - 1) + 1)R".utf8))
                } else {
                    try LocalChatWire.require(value() == 5, "Unsupported terminal status query")
                    replies.append(Array("\u{1b}[0n".utf8))
                }
            case "c": replies.append(Array("\u{1b}[?1;2c".utf8))
            case "m", "q": break  // Color/style cannot supply or alter observed answer text.
            default: throw LocalChatWire.Failure(description: "Unsupported terminal CSI \(final)")
            }
        }

        func phase(prompt: String) -> (String, String)? {
            let lines = display.map { $0.trimmingCharacters(in: .whitespaces) }
            guard lines[0].hasSuffix("fleet · ollama · qwen2.5:0.5b"),
                lines[0].contains("WENDY CHAT")
            else { return nil }
            let viewport = Array(lines[4..<(rows - 7)])
            let status = lines[rows - 7]
            let idle = status == "Ready · mic muted" && lines[rows - 1].contains("Enter send")
            if idle && !viewport.contains("You") && viewport.contains("Build something with Wendy")
            {
                return ("ready", "")
            }
            guard let start = viewport.firstIndex(of: "You"), start + 4 <= viewport.count,
                Array(viewport[(start + 1)..<(start + 4)]) == [prompt, "", "Wendy"]
            else { return nil }
            let answer = viewport.dropFirst(start + 4).joined(separator: " ").split(
                whereSeparator: {
                    $0.isWhitespace
                }).joined(separator: " ")
            if !answer.isEmpty && idle { return ("complete", answer) }
            if !answer.isEmpty && status.contains("Responding · mic muted")
                && lines[rows - 1].contains("Enter queue")
            {
                return ("streaming", answer)
            }
            return nil
        }
    }

#endif
