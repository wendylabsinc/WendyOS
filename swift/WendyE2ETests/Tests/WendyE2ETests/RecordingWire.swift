import Foundation

struct RecordingVerificationError: Error, CustomStringConvertible {
    let description: String
    init(_ reason: String) { description = reason }
}

/// Wire values used by wendy.agent.apps.v1.recording. Keep all fields when
/// comparing a sender envelope, including fields this fixture does not inspect.
struct RecordingWire: Equatable {
    enum Value: Equatable {
        case integer(UInt64)
        case fixed64(UInt64)
        case bytes(Data)
        case fixed32(UInt32)
    }

    private(set) var fields: [UInt32: [Value]] = [:]

    init(_ data: Data) throws {
        var offset = data.startIndex
        func take(_ count: Int) throws -> Data {
            guard count <= data.endIndex - offset else {
                throw RecordingVerificationError("Truncated protobuf field")
            }
            defer { offset += count }
            return data[offset..<(offset + count)]
        }
        func varint() throws -> UInt64 {
            var value: UInt64 = 0
            for shift in stride(from: 0, through: 63, by: 7) {
                guard offset < data.endIndex else {
                    throw RecordingVerificationError("Truncated varint")
                }
                let byte = data[offset]
                offset += 1
                guard shift < 63 || byte <= 1 else {
                    throw RecordingVerificationError("Varint overflow")
                }
                value |= UInt64(byte & 0x7f) << shift
                if byte < 128 { return value }
            }
            throw RecordingVerificationError("Unterminated varint")
        }
        while offset < data.endIndex {
            let tag = try varint()
            guard (1...0x1fff_ffff).contains(tag >> 3) else {
                throw RecordingVerificationError("Invalid protobuf field number")
            }
            let value: Value
            switch tag & 7 {
            case 0: value = .integer(try varint())
            case 1:
                value = .fixed64(
                    try take(8).withUnsafeBytes {
                        UInt64(littleEndian: $0.loadUnaligned(as: UInt64.self))
                    }
                )
            case 2:
                let length = try varint()
                guard length <= UInt64(data.endIndex - offset) else {
                    throw RecordingVerificationError("Invalid protobuf field length")
                }
                value = .bytes(try take(Int(length)))
            case 5:
                value = .fixed32(
                    try take(4).withUnsafeBytes {
                        UInt32(littleEndian: $0.loadUnaligned(as: UInt32.self))
                    }
                )
            default: throw RecordingVerificationError("Invalid wire type for recording schema")
            }
            fields[UInt32(tag >> 3), default: []].append(value)
        }
    }

    func bytes(_ field: UInt32) throws -> Data {
        guard let values = fields[field], values.count == 1, case .bytes(let value) = values[0]
        else {
            throw RecordingVerificationError("Expected one bytes field \(field)")
        }
        return value
    }

    func string(_ field: UInt32) throws -> String {
        if fields[field] == nil { return "" }
        guard let value = try String(data: bytes(field), encoding: .utf8) else {
            throw RecordingVerificationError("Invalid UTF-8 in field \(field)")
        }
        return value
    }

    func integer(_ field: UInt32) throws -> Int64 {
        guard let values = fields[field] else { return 0 }
        guard values.count == 1, case .integer(let value) = values[0] else {
            throw RecordingVerificationError("Invalid integer field \(field)")
        }
        return Int64(bitPattern: value)
    }

    func message(_ field: UInt32) throws -> Self { try Self(bytes(field)) }

    /// The field order of two serialized messages may differ. Compare the
    /// embedded timing and input messages independently of their wire order.
    func matchesRecord(_ other: Self) throws -> Bool {
        let nested: Set<UInt32> = [5, 7]
        guard
            fields.filter({ !nested.contains($0.key) })
                == other.fields.filter({ !nested.contains($0.key) })
        else { return false }
        for field in nested {
            let lhs = fields[field] ?? []
            let rhs = other.fields[field] ?? []
            guard lhs.count == rhs.count else { return false }
            for (x, y) in zip(lhs, rhs) {
                guard case .bytes(let a) = x, case .bytes(let b) = y, try Self(a) == Self(b) else {
                    return false
                }
            }
        }
        return true
    }

    /// Protobuf permits both packed and unpacked repeated doubles.
    func doubles(_ field: UInt32) throws -> [Double] {
        var result: [Double] = []
        for value in fields[field] ?? [] {
            switch value {
            case .fixed64(let bits): result.append(Double(bitPattern: bits))
            case .bytes(let bytes):
                guard bytes.count.isMultiple(of: 8) else {
                    throw RecordingVerificationError("Partial packed double")
                }
                try bytes.withUnsafeBytes { (buffer: UnsafeRawBufferPointer) in
                    for i in stride(from: 0, to: buffer.count, by: 8) {
                        guard result.count < 3 else {
                            throw RecordingVerificationError("Extra temperature sample")
                        }
                        result.append(
                            Double(
                                bitPattern: UInt64(
                                    littleEndian: buffer.loadUnaligned(
                                        fromByteOffset: i,
                                        as: UInt64.self
                                    )
                                )
                            )
                        )
                    }
                }
            default: throw RecordingVerificationError("Invalid double field \(field)")
            }
        }
        return result
    }
}
