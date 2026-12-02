#if os(Linux)
    import Foundation
    import Testing

    /// Episode manifests and campaign records have different shapes. Preserve integral boot timestamps
    /// exactly, including when comparing the attributes of an event and its triggering prediction.
    enum MediaJSON: Codable, Equatable, Sendable {
        case object([String: Self])
        case array([Self])
        case string(String)
        case integer(Int64)
        case number(Double)
        case bool(Bool)
        case null

        init(from decoder: any Decoder) throws {
            let c = try decoder.singleValueContainer()
            if c.decodeNil() {
                self = .null
            } else if let b = try? c.decode(Bool.self) {
                self = .bool(b)
            } else if let n = try? c.decode(Int64.self) {
                self = .integer(n)
            } else if let n = try? c.decode(Double.self) {
                self = .number(n)
            } else if let s = try? c.decode(String.self) {
                self = .string(s)
            } else if let a = try? c.decode([Self].self) {
                self = .array(a)
            } else {
                self = .object(try c.decode([String: Self].self))
            }
        }

        func encode(to encoder: any Encoder) throws {
            var c = encoder.singleValueContainer()
            switch self {
            case .null: try c.encodeNil()
            case .object(let x): try c.encode(x)
            case .array(let x): try c.encode(x)
            case .string(let x): try c.encode(x)
            case .integer(let x): try c.encode(x)
            case .number(let x): try c.encode(x)
            case .bool(let x): try c.encode(x)
            }
        }

        subscript(key: String) -> Self {
            guard case .object(let fields) = self else { return .null }
            return fields[key] ?? .null
        }

        var text: String {
            get throws {
                guard case .string(let s) = self else {
                    throw MediaEvidenceError("Expected string, found \(self)")
                }
                return s
            }
        }
        var int: Int64 {
            get throws {
                guard case .integer(let i) = self else {
                    throw MediaEvidenceError("Expected integer, found \(self)")
                }
                return i
            }
        }
        var double: Double {
            get throws {
                if case .number(let n) = self { return n }
                return try Double(int)
            }
        }
        var rows: [Self] {
            get throws {
                guard case .array(let a) = self else {
                    throw MediaEvidenceError("Expected array, found \(self)")
                }
                return a
            }
        }
        var optionalRows: [Self] { get throws { try self == .null ? [] : rows } }

        static func parse(_ data: Data) throws -> Self {
            _ = try TelemetryEpisodeFixture.jsonObject(data, in: "media episode JSON")
            return try JSONDecoder().decode(Self.self, from: data)
        }
        static func read(_ file: URL) throws -> Self { try parse(Data(contentsOf: file)) }
        static func lines(_ file: URL) throws -> [Self] {
            var lines = try Data(contentsOf: file).split(
                separator: 10,
                omittingEmptySubsequences: false
            )
            if lines.last?.isEmpty == true { lines.removeLast() }
            return try lines.map { line in
                return try parse(line)
            }
        }

        func store(_ file: URL) throws {
            try JSONEncoder().encode(self).write(to: file, options: .withoutOverwriting)
        }
    }

    struct MediaEvidenceError: Error, CustomStringConvertible {
        let description: String
        init(_ reason: String) { description = reason }
    }

    func mediaRequire(_ condition: @autoclosure () throws -> Bool, _ why: String) throws {
        guard try condition() else { throw MediaEvidenceError(why) }
    }

    extension Collection {
        fileprivate var onlyElement: Element? { count == 1 ? first : nil }
    }
    extension Array where Element == MediaJSON {
        func only(_ what: String) throws -> MediaJSON {
            guard let item = onlyElement else {
                throw MediaEvidenceError("Expected one \(what), found \(count)")
            }
            return item
        }
    }

#endif
